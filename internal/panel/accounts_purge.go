package panel

import (
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
	"github.com/misakano7545/workbuddy2api-panel/internal/pool"
)

// Older "request illegal" reasons were written without checking the numeric
// code. Only the previously verified wording and the new marker are safe.
func isConfirmedBan(reason string) bool {
	switch reason {
	case pool.ConfirmedUpstreamBanReason,
		"account restricted by upstream (11140 unusual activity); appeal in WorkBuddy (submit feedback) to lift the restriction":
		return true
	}
	return false
}

func (p *Panel) accountsPurgeBanned(w http.ResponseWriter, r *http.Request) {
	// Even a panel configured without a key must not accept a destructive
	// cross-origin browser POST.
	var origin http.CrossOriginProtection
	if err := origin.Check(r); err != nil {
		writeErr(w, http.StatusForbidden, "cross-origin purge request denied")
		return
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(query["realm"]) > 1 {
		writeErr(w, http.StatusBadRequest, "invalid realm query")
		return
	}
	realm := query.Get("realm")
	if realm != "" && realm != "cn" && realm != "global" {
		writeErr(w, http.StatusBadRequest, "realm must be cn or global")
		return
	}
	// Same lock order as accountRemove, with the import lock outermost so a
	// registrar retry cannot rewrite the credential during removal.
	p.ops.mu.Lock()
	defer p.ops.mu.Unlock()
	p.proxyAccountMu.Lock()
	defer p.proxyAccountMu.Unlock()
	p.reloadMu.Lock()
	defer p.reloadMu.Unlock()

	type failure struct {
		UID   string `json:"uid"`
		Error string `json:"error"`
	}
	failures := make([]failure, 0)
	removed := 0
	var sources map[string][]string
	for _, st := range p.cfg.Pool.List() {
		if !st.Disabled || !isConfirmedBan(st.Reason) || (realm != "" && st.Realm != realm) {
			continue
		}
		a := p.cfg.Pool.AuthByUID(st.UID)
		if a == nil {
			failures = append(failures, failure{st.UID, "账号状态已变化，请刷新后核对"})
			continue
		}
		if sources == nil {
			sources, err = findPurgeSources(p.cfg.AuthDir)
			if err != nil {
				writeErr(w, http.StatusInternalServerError, "读取凭证目录失败："+err.Error())
				return
			}
		}
		paths := sources[st.UID]
		if len(paths) > 1 || (len(paths) == 1 && filepath.Clean(paths[0]) != filepath.Clean(a.FilePath)) {
			failures = append(failures, failure{st.UID, "发现同 UID 的其他凭证，请逐一核对后移除"})
			continue
		}
		ok, err := p.cfg.Pool.RemoveDisabledIf(st.UID, st.Reason, st.DisabledAt, a, (*auth.Auth).RemoveCredential)
		if err != nil {
			failures = append(failures, failure{st.UID, err.Error()})
			continue
		}
		if !ok {
			failures = append(failures, failure{st.UID, "账号状态已变化，请刷新后核对"})
			continue
		}
		removed++
		if p.cfg.ProxyPool != nil {
			if err := p.cfg.ProxyPool.Unbind(st.UID); err != nil {
				failures = append(failures, failure{st.UID, "凭证已删除，清理代理绑定失败：" + err.Error()})
			}
		}
	}
	if removed > 0 {
		p.cfg.Pool.Flush()
	}
	log.Printf("panel: purge banned accounts realm=%q removed=%d errors=%d", realm, removed, len(failures))
	writeJSON(w, http.StatusOK, map[string]any{"ok": len(failures) == 0, "removed": removed, "errors": failures})
}

// A second credential with the same UID may belong to a different entitlement.
// Leave these records for manual review instead of deleting the wrong one or
// letting a duplicate resurrect the account on the next directory scan.
func findPurgeSources(dir string) (map[string][]string, error) {
	sources := make(map[string][]string)
	if dir == "" {
		return sources, nil
	}
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return sources, nil
	}
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		match, _ := filepath.Match("workbuddy*.json", entry.Name())
		if !match || entry.IsDir() {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		if a, err := auth.ReadCredentialFile(path); err == nil {
			sources[a.UID] = append(sources[a.UID], path)
		}
	}
	return sources, nil
}
