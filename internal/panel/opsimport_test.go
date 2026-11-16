package panel

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
	"github.com/misakano7545/workbuddy2api-panel/internal/pool"
	"github.com/misakano7545/workbuddy2api-panel/internal/upstream"
)

const opsTestKey = "test-key"

// opsJWT 拼一个不验签的测试 JWT（网关只读 payload）。
func opsJWT(claims map[string]any) string {
	raw, _ := json.Marshal(claims)
	return "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9." + base64.RawURLEncoding.EncodeToString(raw) + ".sig"
}

// opsEnv 一套导入网关测试环境：上游全部回 404（导入后的激活 / 签到 / 查余额只记日志），
// upstreamCalls 记上游被打了几次、最后一次带的是哪个令牌。
type opsEnv struct {
	dir           string
	pool          *pool.Pool
	panel         *Panel
	h             http.Handler
	upstreamCalls atomic.Int32
	lastBearer    atomic.Value
}

func newOpsEnv(t *testing.T, dir string) *opsEnv {
	t.Helper()
	e := &opsEnv{dir: dir, pool: pool.New("")}
	up := &upstream.Client{
		HTTP: &http.Client{Transport: roundTripFunc2(func(r *http.Request) (*http.Response, error) {
			e.upstreamCalls.Add(1)
			e.lastBearer.Store(r.Header.Get("Authorization"))
			return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
		})},
		ChatBaseCN: "https://cn.example", WebBaseCN: "https://cn.example", BillingBaseCN: "https://cn.example",
	}
	e.panel = New(Config{
		Pool: e.pool, Upstream: up, AuthDir: filepath.Join(dir, "auths"),
		APIKey: "panel-key", ImportKey: opsTestKey,
		ImportReceiptFile: filepath.Join(dir, "data", "import-receipts.json"),
	})
	e.h = e.panel.OpsHandler()
	// 导入后的动作在后台跑：收尾后再让 TempDir 清理，否则它可能还在写凭证文件。
	t.Cleanup(e.panel.ops.wg.Wait)
	return e
}

func (e *opsEnv) do(method, path, key, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec
}

func opsBody(importID, revision, at, rt string) string {
	raw, _ := json.Marshal(map[string]any{
		"import_id": importID, "credential_revision": revision,
		"credential": map[string]any{
			"accessToken": at, "refreshToken": rt, "expiresIn": 3600, "refreshExpiresIn": 7200, "tokenType": "Bearer",
		},
	})
	return string(raw)
}

func decodeReceipt(t *testing.T, rec *httptest.ResponseRecorder) opsReceipt {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	var got opsReceipt
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("receipt: %v body=%s", err, rec.Body)
	}
	return got
}

// 对端给的验收用例原样：导入 → 回执逐字段对得上；再查同一个 import_id 拿到同一份回执，
// 没导入过的 id 是 404。persisted / loaded 不能只是嘴上说：文件要在、池里要有。
func TestOpsImportAcceptance(t *testing.T) {
	e := newOpsEnv(t, t.TempDir())
	const importID = "11111111-1111-1111-1111-111111111111"
	// 对端文档里的测试令牌：payload 是 {"sub":"test-uid-123"}。
	const at = "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiJ0ZXN0LXVpZC0xMjMifQ.sig"

	before := time.Now().Add(-time.Second)
	rec := e.do("POST", "/ops/accounts/import", opsTestKey, opsBody(importID, "abc123", at, "rt-test"))
	got := decodeReceipt(t, rec)
	want := opsReceipt{Protocol: "wb-delivery-v1", ImportID: importID, CredentialRevision: "abc123",
		UID: "test-uid-123", State: "confirmed", Persisted: true, Loaded: true, Realm: "intl"}
	confirmedAt, err := time.Parse(time.RFC3339, got.ConfirmedAt)
	if err != nil || confirmedAt.Before(before) {
		t.Errorf("confirmed_at=%q 应是此刻的 RFC3339 时间（err=%v）", got.ConfirmedAt, err)
	}
	want.ConfirmedAt = got.ConfirmedAt
	if got != want {
		t.Fatalf("回执不符\n got %+v\nwant %+v", got, want)
	}

	// persisted：凭证文件在盘上，重启后 LoadDir 读得回来。
	auths, err := auth.LoadDir(filepath.Join(e.dir, "auths"))
	if err != nil || len(auths) != 1 {
		t.Fatalf("LoadDir: %d 个账号 err=%v，want 1", len(auths), err)
	}
	if a := auths[0]; a.UID != "test-uid-123" || a.AccessToken != at || a.RefreshToken != "rt-test" || a.Realm() != "global" {
		t.Errorf("落盘凭证不符: uid=%s realm=%s", a.UID, a.Realm())
	}
	// loaded：账号在池里、选得到；令牌里没有签发域时按国际版 workbuddy.ai 入池。
	inPool := e.pool.AuthByUID("test-uid-123")
	if inPool == nil || e.pool.Pick() == nil {
		t.Fatalf("账号应已在池里且可选")
	}
	if inPool.Realm() != "global" || inPool.DomainValue() != "www.workbuddy.ai" {
		t.Errorf("realm=%s domain=%s want global / www.workbuddy.ai", inPool.Realm(), inPool.DomainValue())
	}
	// 过期时刻：令牌没有 exp 时按 expiresIn 算。
	if exp := auths[0].ExpiresAt; exp < before.Unix()+3600 || exp > time.Now().Unix()+3600 {
		t.Errorf("ExpiresAt=%d 应约等于 now+3600", exp)
	}

	// 幂等查询：同一份回执（原文一致）；没导入过的 id → 404。
	q := e.do("GET", "/ops/imports/"+importID, opsTestKey, "")
	if q.Code != http.StatusOK || q.Body.String() != rec.Body.String() {
		t.Errorf("查询回执 code=%d\n got %s\nwant %s", q.Code, q.Body, rec.Body)
	}
	if q := e.do("GET", "/ops/imports/22222222-2222-2222-2222-222222222222", opsTestKey, ""); q.Code != http.StatusNotFound {
		t.Errorf("未导入过的 id code=%d want 404", q.Code)
	}

	// 导入后的动作在后台跑，且用的是刚导入的令牌。
	e.panel.ops.wg.Wait()
	calls := e.upstreamCalls.Load()
	if calls == 0 || e.lastBearer.Load() != "Bearer "+at {
		t.Errorf("导入后应带新令牌打上游（激活 / 查余额），calls=%d bearer=%v", calls, e.lastBearer.Load())
	}

	// 同一个 import_id 重发：回当时那份回执，不再动账号、不再打上游。
	again := e.do("POST", "/ops/accounts/import", opsTestKey, opsBody(importID, "abc123", at, "rt-test"))
	if again.Code != http.StatusOK || again.Body.String() != rec.Body.String() {
		t.Errorf("重发应回同一份回执 code=%d body=%s", again.Code, again.Body)
	}
	e.panel.ops.wg.Wait()
	if n := e.upstreamCalls.Load(); n != calls {
		t.Errorf("重发不该再做导入后动作：上游调用 %d → %d", calls, n)
	}
	// 同一个 import_id 换了凭据版本：不是重发，拒绝。
	if rec := e.do("POST", "/ops/accounts/import", opsTestKey, opsBody(importID, "other-rev", at, "rt-test")); rec.Code != http.StatusConflict {
		t.Errorf("import_id 复用于另一版凭据 code=%d want 409", rec.Code)
	}

	// 排障查询：在池 → 状态；不在池 → 404。响应里不能出现令牌。
	acc := e.do("GET", "/ops/accounts/test-uid-123", opsTestKey, "")
	if acc.Code != http.StatusOK || !strings.Contains(acc.Body.String(), `"in_pool":true`) ||
		strings.Contains(acc.Body.String(), at) || strings.Contains(acc.Body.String(), "rt-test") {
		t.Errorf("账号查询 code=%d body=%s", acc.Code, acc.Body)
	}
	if acc := e.do("GET", "/ops/accounts/nope", opsTestKey, ""); acc.Code != http.StatusNotFound {
		t.Errorf("不在池的账号 code=%d want 404", acc.Code)
	}
}

// 鉴权：只认导入密钥。面板 api_key 不行；没配导入密钥时整组接口关闭而不是放行。
func TestOpsImportAuth(t *testing.T) {
	e := newOpsEnv(t, t.TempDir())
	body := opsBody("i1", "r1", opsJWT(map[string]any{"sub": "u1"}), "rt")
	for name, key := range map[string]string{"不带密钥": "", "密钥错": "wrong", "面板 api_key": "panel-key"} {
		for _, req := range [][2]string{{"POST", "/ops/accounts/import"}, {"GET", "/ops/imports/i1"}, {"GET", "/ops/accounts/u1"}} {
			if rec := e.do(req[0], req[1], key, body); rec.Code != http.StatusUnauthorized {
				t.Errorf("%s %s %s: code=%d want 401", name, req[0], req[1], rec.Code)
			}
		}
	}
	if e.pool.AuthByUID("u1") != nil {
		t.Fatalf("未通过鉴权的请求不得入池")
	}

	off := New(Config{Pool: pool.New(""), AuthDir: t.TempDir()}).OpsHandler()
	rec := httptest.NewRecorder()
	off.ServeHTTP(rec, httptest.NewRequest("POST", "/ops/accounts/import", strings.NewReader(body)))
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("没配导入密钥 code=%d want 503（不能当免鉴权放行）", rec.Code)
	}
}

// 请求体不合格一律 400，且什么都不落盘。
func TestOpsImportRejectsBadRequests(t *testing.T) {
	e := newOpsEnv(t, t.TempDir())
	good := opsJWT(map[string]any{"sub": "u1"})
	for name, body := range map[string]string{
		"不是 JSON":        `{`,
		"缺 import_id":    opsBody("", "r1", good, "rt"),
		"缺 revision":     opsBody("i1", "", good, "rt"),
		"缺 accessToken":  opsBody("i1", "r1", "", "rt"),
		"缺 refreshToken": opsBody("i1", "r1", good, ""),
		"令牌不是 JWT":       opsBody("i1", "r1", "not-a-jwt", "rt"),
		"令牌没有 sub":       opsBody("i1", "r1", opsJWT(map[string]any{"iss": "x"}), "rt"),
		"sub 带路径字符（防穿越）": opsBody("i1", "r1", opsJWT(map[string]any{"sub": "../../evil"}), "rt"),
	} {
		if rec := e.do("POST", "/ops/accounts/import", opsTestKey, body); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: code=%d want 400 body=%s", name, rec.Code, rec.Body)
		}
	}
	if len(e.pool.List()) != 0 {
		t.Errorf("被拒的请求不得入池: %+v", e.pool.List())
	}
	if entries, _ := os.ReadDir(filepath.Join(e.dir, "auths")); len(entries) != 0 {
		t.Errorf("被拒的请求不得落盘: %v", entries)
	}
}

// 回执要落盘：进程重启后（换一个 Panel 读同一个文件）仍查得到。
func TestOpsImportReceiptSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	e := newOpsEnv(t, dir)
	rec := e.do("POST", "/ops/accounts/import", opsTestKey, opsBody("i1", "r1", opsJWT(map[string]any{"sub": "u1"}), "rt"))
	decodeReceipt(t, rec)

	restarted := newOpsEnv(t, dir)
	q := restarted.do("GET", "/ops/imports/i1", opsTestKey, "")
	if q.Code != http.StatusOK || q.Body.String() != rec.Body.String() {
		t.Errorf("重启后回执 code=%d\n got %s\nwant %s", q.Code, q.Body, rec.Body)
	}
}

// 同一个 uid 再次导入：按 uid 更新而不是多出一个号；但只在推来的令牌比池里的新时才换。
//
// 变异判据：去掉 opsImport 里 fresh 的过期时刻比较，「重推旧凭据」那步会把池里已轮换的
// 令牌换回旧值（cur-at → old-at），断言变红。
func TestOpsImportSameUIDUpdatesOnlyWhenNewer(t *testing.T) {
	e := newOpsEnv(t, t.TempDir())
	now := time.Now().Unix()
	oldAT := opsJWT(map[string]any{"sub": "u1", "exp": now + 1000})
	decodeReceipt(t, e.do("POST", "/ops/accounts/import", opsTestKey, opsBody("i1", "r1", oldAT, "old-rt")))
	e.panel.ops.wg.Wait()

	// 池里的令牌被保活轮换过（模拟）：新 AT / RT、过期时刻更晚，并且有了昵称。
	inPool := e.pool.AuthByUID("u1")
	inPool.Lock()
	inPool.AccessToken, inPool.RefreshToken, inPool.ExpiresAt, inPool.Nickname = "cur-at", "cur-rt", now+5000, "小号"
	inPool.Unlock()

	// 对端把早先那份凭据换个 import_id 重推：照单全收会把 RT 换回已作废的那份。
	stale := decodeReceipt(t, e.do("POST", "/ops/accounts/import", opsTestKey, opsBody("i2", "r1", oldAT, "old-rt")))
	if stale.UID != "u1" || !stale.Persisted || !stale.Loaded {
		t.Errorf("重推旧凭据仍应确认（账号确实在池且已落盘）: %+v", stale)
	}
	if got := e.pool.AuthByUID("u1"); got.AccessTokenValue() != "cur-at" || got.RefreshTokenValue() != "cur-rt" {
		t.Fatalf("旧凭据不得覆盖池里已轮换的令牌: at=%s", got.AccessTokenValue())
	}
	if onDisk, _ := auth.LoadDir(filepath.Join(e.dir, "auths")); len(onDisk) != 1 || onDisk[0].AccessToken != "cur-at" {
		t.Fatalf("回执说 persisted：盘上应是池里现行的那份，得到 %+v", onDisk)
	}

	// 真正的新凭据（过期时刻更晚）：换上，昵称沿用，池里仍只有这一个号。
	newAT := opsJWT(map[string]any{"sub": "u1", "exp": now + 9000})
	decodeReceipt(t, e.do("POST", "/ops/accounts/import", opsTestKey, opsBody("i3", "r3", newAT, "new-rt")))
	got := e.pool.AuthByUID("u1")
	if got.AccessTokenValue() != newAT || got.RefreshTokenValue() != "new-rt" || got.Nickname != "小号" {
		t.Errorf("新凭据应换上且保留昵称: at 换了=%v nickname=%q", got.AccessTokenValue() == newAT, got.Nickname)
	}
	if n := len(e.pool.List()); n != 1 {
		t.Errorf("同一 uid 应只占一个号，池里有 %d 个", n)
	}

	// 池里那份已被判死（禁用）：推来的哪怕过期时刻更早也换上，并解除禁用。
	e.pool.Disable("u1", "12153 session dead")
	olderAT := opsJWT(map[string]any{"sub": "u1", "exp": now + 100})
	decodeReceipt(t, e.do("POST", "/ops/accounts/import", opsTestKey, opsBody("i4", "r4", olderAT, "rt4")))
	if st, _ := e.pool.Status("u1"); st.Disabled || e.pool.AuthByUID("u1").AccessTokenValue() != olderAT {
		t.Errorf("禁用号应换上推来的凭据并恢复: disabled=%v", st.Disabled)
	}
}

// 账号归国内还是国际只能看令牌的签发域；回执里的 realm 用对端的口径（cn / intl）。
func TestOpsImportRealmFromIssuer(t *testing.T) {
	for _, tc := range []struct {
		iss, realm, domain string
	}{
		{"https://www.workbuddy.ai/auth/realms/copilot", "global", "www.workbuddy.ai"},
		{"https://auth.codebuddy.ai/realms/x", "global", "www.codebuddy.ai"},
		{"https://copilot.tencent.com/auth/realms/copilot", "cn", ""},
		{"www.codebuddy.cn", "cn", ""},
		{"", "global", opsFallbackDomain},
		{"https://unknown.example/issuer", "global", opsFallbackDomain},
	} {
		if realm, domain := opsRealm(tc.iss); realm != tc.realm || domain != tc.domain {
			t.Errorf("opsRealm(%q) = %s / %q want %s / %q", tc.iss, realm, domain, tc.realm, tc.domain)
		}
	}

	e := newOpsEnv(t, t.TempDir())
	cn := opsJWT(map[string]any{"sub": "cn1", "iss": "https://copilot.tencent.com/auth/realms/copilot"})
	if got := decodeReceipt(t, e.do("POST", "/ops/accounts/import", opsTestKey, opsBody("i1", "r1", cn, "rt"))); got.Realm != "cn" {
		t.Errorf("国内签发域的回执 realm=%q want cn", got.Realm)
	}
	if a := e.pool.AuthByUID("cn1"); a == nil || a.Realm() != "cn" {
		t.Errorf("国内签发域的账号应进国内池")
	}
}

// GET /ops/pool：推送方查账号池此刻的可用情况——国内 / 国际 / 全池各有多少号、多少可用、
// 剩余多少积分。数字与面板首页的概况是同一份统计；域名用对端口径（cn / intl）。
func TestOpsPoolStatus(t *testing.T) {
	e := newOpsEnv(t, t.TempDir())
	cnISS := "https://copilot.tencent.com/auth/realms/copilot"
	for i, claims := range []map[string]any{
		{"sub": "g1"}, {"sub": "g2"}, {"sub": "g3"},
		{"sub": "c1", "iss": cnISS}, {"sub": "c2", "iss": cnISS},
	} {
		id := string(rune('a' + i))
		decodeReceipt(t, e.do("POST", "/ops/accounts/import", opsTestKey, opsBody("imp-"+id, "rev-"+id, opsJWT(claims), "rt")))
	}
	e.panel.ops.wg.Wait()
	// 余额与状态：g1 可用 300/500，g2 可用 100/500，g3 禁用 50/500；c1 可用 80/100，c2 暂停 20/100。
	// 禁用号的余额是封号前的冻结快照，池子对它一律报 0（pool.activeCredits），所以 g3 的
	// 50/500 不进任何一项积分；暂停号照常保号、余额是真的，照算。
	for uid, c := range map[string][2]int64{"g1": {300, 500}, "g2": {100, 500}, "g3": {50, 500}, "c1": {80, 100}, "c2": {20, 100}} {
		e.pool.ReenableIfCredits(uid, c[0], c[1])
	}
	e.pool.Disable("g3", "test")
	e.pool.Pause("c2")

	rec := e.do("GET", "/ops/pool", opsTestKey, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body)
	}
	var got struct {
		Protocol    string       `json:"protocol"`
		GeneratedAt string       `json:"generated_at"`
		CN          realmSummary `json:"cn"`
		Intl        realmSummary `json:"intl"`
		All         realmSummary `json:"all"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("%v body=%s", err, rec.Body)
	}
	if _, err := time.Parse(time.RFC3339, got.GeneratedAt); err != nil || got.Protocol != "wb-delivery-v1" {
		t.Errorf("protocol=%q generated_at=%q", got.Protocol, got.GeneratedAt)
	}
	wantIntl := realmSummary{Total: 3, Available: 2, Disabled: 1, Credits: 400, CreditsTotal: 1000, AvailableCredits: 400}
	wantCN := realmSummary{Total: 2, Available: 1, Paused: 1, Credits: 100, CreditsTotal: 200, AvailableCredits: 80}
	wantAll := realmSummary{Total: 5, Available: 3, Paused: 1, Disabled: 1, Credits: 500, CreditsTotal: 1200, AvailableCredits: 480}
	if got.Intl != wantIntl || got.CN != wantCN || got.All != wantAll {
		t.Errorf("GET /ops/pool 不符\n intl %+v want %+v\n   cn %+v want %+v\n  all %+v want %+v", got.Intl, wantIntl, got.CN, wantCN, got.All, wantAll)
	}

	// 与导入同一把密钥：不带 / 带错 / 带面板 api_key 都是 401。
	for _, key := range []string{"", "wrong", "panel-key"} {
		if rec := e.do("GET", "/ops/pool", key, ""); rec.Code != http.StatusUnauthorized {
			t.Errorf("key=%q: code=%d want 401", key, rec.Code)
		}
	}
}
