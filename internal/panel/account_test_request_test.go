package panel

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/misakano7545/workbuddy2api-panel/internal/server"
)

func TestAccountTestRequestRequiresKeyAndUsesDefaults(t *testing.T) {
	calls := 0
	p := New(Config{
		APIKey: "panel-test-key",
		TestAccount: func(_ context.Context, uid, model, prompt string) (server.AccountTestResult, error) {
			calls++
			if uid != "account-1" || model != "deepseek-v4.1-flash" || prompt != "hi" {
				t.Fatalf("unexpected test arguments: %q, %q, %q", uid, model, prompt)
			}
			return server.AccountTestResult{}, nil
		},
	})
	for _, tc := range []struct {
		key, body, origin string
		want              int
	}{
		{"", `{}`, "", http.StatusUnauthorized},
		{"panel-test-key", `{}`, "http://other.example", http.StatusForbidden},
		{"panel-test-key", `{} {}`, "", http.StatusBadRequest},
		{"panel-test-key", `{}`, "", http.StatusOK},
	} {
		req := httptest.NewRequest(http.MethodPost, "/panel/api/accounts/account-1/test", strings.NewReader(tc.body))
		if tc.key != "" {
			req.Header.Set("Authorization", "Bearer "+tc.key)
		}
		if tc.origin != "" {
			req.Header.Set("Origin", tc.origin)
		}
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Fatalf("body %q: status %d, want %d (%s)", tc.body, rec.Code, tc.want, rec.Body)
		}
	}
	if calls != 1 {
		t.Fatalf("probe called %d times, want 1", calls)
	}
}
