package server

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// /ops/ 只在注入了账号导入网关时挂载，请求原样转给它——鉴权由网关自己做（导入密钥），
// 不经过 api_key。没注入时这组路径不存在（404），不会出现「免密导入」。
func TestOpsMountedOnlyWhenConfigured(t *testing.T) {
	hit := ""
	ops := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit = r.URL.Path
		w.WriteHeader(http.StatusTeapot)
	})
	on := NewHandler(Config{APIKey: "k", Ops: ops})
	w := httptest.NewRecorder()
	on.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/ops/accounts/import", nil))
	if w.Code != http.StatusTeapot || hit != "/ops/accounts/import" {
		t.Fatalf("注入后 /ops/ 应转给网关：code=%d hit=%q", w.Code, hit)
	}

	off := NewHandler(Config{APIKey: "k"})
	w = httptest.NewRecorder()
	off.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/ops/accounts/import", nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("未注入时 /ops/ 应为 404，得到 %d", w.Code)
	}
}
