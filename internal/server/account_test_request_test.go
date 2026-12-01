package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
	"github.com/misakano7545/workbuddy2api-panel/internal/pool"
	"github.com/misakano7545/workbuddy2api-panel/internal/upstream"
)

func TestAccountRequestAppliesDetectedModelRateLimit(t *testing.T) {
	const model = "deepseek-v4.1-flash"
	reset := time.Now().In(upstream.SoftRateResetLoc()).Add(time.Hour).Truncate(time.Second)
	msg := fmt.Sprintf("This model has exceeded the usage limit, will reset at %s UTC+8", reset.Format("2006-01-02 15:04:05"))
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"HTTP", 429, fmt.Sprintf(`{"code":6004,"msg":%q}`, msg)},
		{"SSE", 200, "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"}}]}\n\n" +
			fmt.Sprintf("data: {\"code\":6004,\"msg\":%q}\n\n", msg)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := testPoolWith(
				&auth.Auth{UID: "cn", Domain: "www.codebuddy.cn", AccessToken: "test-cn"},
				&auth.Auth{UID: "global", Domain: "www.workbuddy.ai", AccessToken: "test-global"},
			)
			calls := 0
			up := &upstream.Client{
				GlobalEnabled:  true,
				ChatBaseCN:     "https://cn.example",
				ChatBaseGlobal: "https://global.example",
				HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					calls++
					if r.URL.Host != "global.example" || r.Header.Get("Authorization") != "Bearer test-global" {
						t.Errorf("request wasn't pinned to the global account: %s", r.URL)
					}
					var body struct {
						Model    string `json:"model"`
						Messages []struct {
							Role    string `json:"role"`
							Content string `json:"content"`
						} `json:"messages"`
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Fatalf("read outbound request: %v", err)
					}
					if body.Model != model || len(body.Messages) == 0 || body.Messages[len(body.Messages)-1].Content != "account test message" {
						t.Fatalf("unexpected outbound request: %+v", body)
					}
					return &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
				})},
			}
			h := NewHandler(Config{Pool: p, Upstream: up, GlobalEnabled: true, ModelFallback: func() map[string]string {
				return map[string]string{model: "other-model"}
			}})
			got, err := h.TestAccount(t.Context(), "global", model, "account test message")
			if err != nil || got.OK || got.Status != 429 || got.Model != model || !strings.Contains(got.Message, "6004") || calls != 1 {
				t.Fatalf("result=%+v, err=%v, calls=%d", got, err, calls)
			}
			if lock := p.ModelBlockedForRealm(model, "global"); !lock.Blocked || !lock.Until.Equal(reset) {
				t.Fatalf("expected model lock until %s, got %+v", reset, lock)
			}
			if lock := p.ModelBlockedForRealm(model, "cn"); lock.Blocked {
				t.Fatalf("untested account acquired a lock: %+v", lock)
			}
			if p.InFlight("global") != 0 {
				t.Fatal("account lease was not released")
			}
		})
	}
}

func TestAccountRequestRecordsSuccessOrRestriction(t *testing.T) {
	p := testPoolWith(&auth.Auth{UID: "test", AccessToken: "test-token"})
	calls := 0
	up := newFakeUpstream(t, func(string) (int, string, bool) {
		calls++
		if calls == 1 {
			return 200, sseOK, true
		}
		return 403, `{"code":11140,"msg":"request illegal"}`, false
	})
	h := NewHandler(Config{Pool: p, Upstream: up})
	got, err := h.TestAccount(t.Context(), "test", "glm-5.2", "hi")
	if err != nil || !got.OK || got.Reply != "你好" {
		t.Fatalf("success result=%+v, err=%v", got, err)
	}
	if st, _ := p.Status("test"); st.SuccessCount != 1 || st.TokenUsage.TotalTokens != 2 {
		t.Fatalf("successful call missing from account usage: %+v", st)
	}
	got, err = h.TestAccount(t.Context(), "test", "glm-5.2", "hi")
	if err != nil || got.OK || got.Status != 403 {
		t.Fatalf("restriction result=%+v, err=%v", got, err)
	}
	if st, _ := p.Status("test"); !st.Disabled {
		t.Fatalf("upstream confirmed restriction didn't disable account: %+v", st)
	}
	if _, err = h.TestAccount(t.Context(), "test", "glm-5.2", "hi"); err == nil || calls != 2 {
		t.Fatalf("testing a disabled account: err=%v, calls=%d", err, calls)
	}
}

func TestAccountRequestRejectsEmptyStreamAndPreservesConcurrentBan(t *testing.T) {
	p := testPoolWith(&auth.Auth{UID: "test", AccessToken: "test-token"})
	calls := 0
	up := newFakeUpstream(t, func(string) (int, string, bool) {
		calls++
		if calls == 1 {
			return 200, "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"}}]}\n\ndata: [DONE]\n\n", true
		}
		p.Disable("test", "another request confirmed a ban")
		return 200, sseOK, true
	})
	h := NewHandler(Config{Pool: p, Upstream: up})
	got, err := h.TestAccount(t.Context(), "test", "glm-5.2", "hi")
	if err != nil || got.OK {
		t.Fatalf("role-only stream result=%+v, err=%v", got, err)
	}
	if st, _ := p.Status("test"); st.SuccessCount != 0 {
		t.Fatalf("role-only stream was recorded as a success: %+v", st)
	}
	got, err = h.TestAccount(t.Context(), "test", "glm-5.2", "hi")
	if err != nil || !got.OK {
		t.Fatalf("late response result=%+v, err=%v", got, err)
	}
	if st, _ := p.Status("test"); !st.Disabled {
		t.Fatalf("test incorrectly reenabled a banned account: %+v", st)
	}
}

func TestAccountRequestDiscardsResultAfterCredentialReplacement(t *testing.T) {
	for _, tc := range []struct {
		name    string
		replace func(*pool.Pool, *auth.Auth) bool
	}{
		{"upsert", func(p *pool.Pool, a *auth.Auth) bool { p.Add(a); return false }},
		{"reload in place", func(p *pool.Pool, a *auth.Auth) bool {
			if p.Reconcile(a) != pool.ReconcileUpdated {
				panic("reconcile did not adopt fixture credential")
			}
			return false
		}},
		{"remove and readd", func(p *pool.Pool, a *auth.Auth) bool { p.Remove(a.UID); p.Add(a); return true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := testPoolWith(&auth.Auth{UID: "test", AccessToken: "old-test-token", ExpiresAt: 1})
			newAccountAcquired := false
			up := newFakeUpstream(t, func(authz string) (int, string, bool) {
				if authz != "Bearer old-test-token" {
					t.Fatalf("unexpected account credential: %q", authz)
				}
				if tc.replace(p, &auth.Auth{UID: "test", AccessToken: "new-test-token", ExpiresAt: 2}) {
					newAccountAcquired = p.Acquire("test")
				}
				return 403, `{"code":11140,"msg":"request illegal"}`, false
			})
			h := NewHandler(Config{Pool: p, Upstream: up})
			got, err := h.TestAccount(t.Context(), "test", "glm-5.2", "hi")
			if got.OK || got.Status != http.StatusConflict || err != nil {
				t.Fatalf("expected stale state conflict, result=%+v err=%v", got, err)
			}
			if st, _ := p.Status("test"); st.Disabled || st.TokenUsage.RequestCount != 0 {
				t.Fatalf("test affected replacement credential: %+v", st)
			}
			if newAccountAcquired && p.InFlight("test") != 1 {
				t.Fatal("test released the replacement account's request lease")
			}
		})
	}
}
