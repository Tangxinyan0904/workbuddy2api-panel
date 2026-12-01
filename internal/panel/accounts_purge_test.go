package panel

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/pool"
)

func TestAccountsPurgeBannedRemovesOnlyConfirmedBansInRealm(t *testing.T) {
	e := newReloadEnv(t)
	e.panel.cfg.APIKey = "fake-panel-key"
	paths := map[string]string{}
	for _, uid := range []string{"banned", "canonical", "historical", "ambiguous", "manual", "uncertain", "suspect", "healthy"} {
		paths[uid] = e.writeAuth(uid, "fake-at-"+uid, time.Now().Add(time.Hour).Unix())
	}
	e.reload()
	e.pool.Disable("banned", "account restricted by upstream (11140 unusual activity); appeal in WorkBuddy (submit feedback) to lift the restriction")
	e.pool.Disable("canonical", pool.ConfirmedUpstreamBanReason)
	e.pool.Disable("historical", "account banned by upstream (11140 request illegal), re-login required")
	e.pool.Disable("ambiguous", "account restricted by upstream (11140 request illegal); appeal in WorkBuddy (submit feedback) to lift the restriction")
	e.pool.Disable("manual", "面板手动禁用（管理员操作）")
	e.pool.Disable("uncertain", "suspected upstream ban, 11140 request illegal")
	e.pool.NoteSessionDead("suspect")
	for _, uid := range []string{"banned", "canonical"} {
		if err := os.WriteFile(paths[uid]+".bak", []byte("fake backup"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	stale := e.pool.AuthByUID("canonical")
	call := func(realm string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/panel/api/accounts/purge-banned?realm="+realm, nil)
		r.Header.Set("Authorization", "Bearer fake-panel-key")
		e.panel.ServeHTTP(w, r)
		return w
	}
	if w := call("unexpected"); w.Code != http.StatusBadRequest {
		t.Fatalf("invalid realm status = %d", w.Code)
	}
	if w := call("cn&realm=global"); w.Code != http.StatusBadRequest {
		t.Fatalf("ambiguous realm status = %d", w.Code)
	}
	unauthenticated := httptest.NewRequest(http.MethodPost, "/panel/api/accounts/purge-banned", nil)
	w := httptest.NewRecorder()
	e.panel.ServeHTTP(w, unauthenticated)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated purge status = %d", w.Code)
	}
	foreign := httptest.NewRequest(http.MethodPost, "/panel/api/accounts/purge-banned", nil)
	foreign.Header.Set("Authorization", "Bearer fake-panel-key")
	foreign.Header.Set("Sec-Fetch-Site", "cross-site")
	w = httptest.NewRecorder()
	e.panel.ServeHTTP(w, foreign)
	if w.Code != http.StatusForbidden {
		t.Fatalf("cross-site purge status = %d", w.Code)
	}
	for _, scope := range []struct {
		realm string
		want  int
	}{{"global", 0}, {"cn", 2}, {"cn", 0}} {
		w := call(scope.realm)
		var got struct {
			OK      bool `json:"ok"`
			Removed int  `json:"removed"`
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil || !got.OK || got.Removed != scope.want {
			t.Fatalf("realm %q: status %d response %s, want %d removed", scope.realm, w.Code, w.Body.String(), scope.want)
		}
	}
	for uid, path := range paths {
		removed := uid == "banned" || uid == "canonical"
		if _, exists := e.pool.Status(uid); exists == removed {
			t.Errorf("%s in pool = %v, want %v", uid, exists, !removed)
		}
		if _, err := os.Stat(path); (removed && !os.IsNotExist(err)) || (!removed && err != nil) {
			t.Errorf("%s file after purge: %v", uid, err)
		}
		if removed {
			if _, err := os.Stat(path + ".bak"); !os.IsNotExist(err) {
				t.Errorf("%s backup after purge: %v", uid, err)
			}
		}
	}
	if err := stale.SaveAtomic(); err == nil {
		t.Fatal("a previously retained auth handle rewrote removed credentials")
	}
	if _, err := os.Stat(paths["canonical"]); !os.IsNotExist(err) {
		t.Fatalf("credential reappeared after stale write: %v", err)
	}
}

func TestAccountsPurgeBannedPreservesAmbiguousOrReplacedFiles(t *testing.T) {
	e := newReloadEnv(t)
	expires := time.Now().Add(time.Hour).Unix()
	duplicate := e.writeAuth("duplicate", "fake-original-duplicate", expires)
	replaced := e.writeAuth("replaced", "fake-original-replaced", expires)
	e.reload()
	for _, uid := range []string{"duplicate", "replaced"} {
		e.pool.Disable(uid, pool.ConfirmedUpstreamBanReason)
	}
	raw, err := os.ReadFile(duplicate)
	if err != nil {
		t.Fatal(err)
	}
	second := filepath.Join(e.dir, "workbuddy-duplicate-other.json")
	if err := os.WriteFile(second, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	e.writeAuth("replaced", "fake-replacement", expires)
	w := httptest.NewRecorder()
	e.panel.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/panel/api/accounts/purge-banned", nil))
	var got struct {
		OK      bool `json:"ok"`
		Removed int  `json:"removed"`
		Errors  []struct {
			UID string `json:"uid"`
		} `json:"errors"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.OK || got.Removed != 0 || len(got.Errors) != 2 {
		t.Fatalf("status %d response %s, want two failed removals", w.Code, w.Body.String())
	}
	for _, path := range []string{duplicate, second, replaced} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("credential should remain: %v", err)
		}
	}
	for _, uid := range []string{"duplicate", "replaced"} {
		if st, ok := e.pool.Status(uid); !ok || !st.Disabled {
			t.Errorf("%s should remain disabled: %+v", uid, st)
		}
	}
}
