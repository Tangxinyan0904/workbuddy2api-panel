// opsimport.go 账号导入网关（协议 wb-delivery-v1）：注册机注册完 WorkBuddy 账号后把凭据
// 推到这里，网关落盘、入池，并回一份可逐字段核对的回执。
//
//	POST /ops/accounts/import      导入一份凭据
//	GET  /ops/imports/{import_id}  取回某次导入的回执（对端重试前先查，避免重复导入）
//	GET  /ops/accounts/{uid}       账号当前状态（排障用）
//	GET  /ops/pool                 账号池可用情况（国内 / 国际各多少可用、剩余积分）
//
// 鉴权用单独的导入密钥（环境变量 WB2A_IMPORT_KEY），不复用面板 api_key：推送方只该有
// 「送账号进来」这一项权限。没配密钥时 main 不挂载这组接口。
package panel

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
	"github.com/misakano7545/workbuddy2api-panel/internal/httpauth"
	"github.com/misakano7545/workbuddy2api-panel/internal/loginsite"
	"github.com/misakano7545/workbuddy2api-panel/internal/safefile"
)

const (
	opsProtocol = "wb-delivery-v1"
	// opsReceiptKeep 回执保留条数。回执只服务于「重试前先查」，要查的都是最近的导入；
	// 文件每次导入整份重写，不设上限会随账号数无界变大。
	opsReceiptKeep = 5000
	// opsFallbackDomain 令牌里读不出签发域时按国际版这个站点处理（见 opsRealm）。
	opsFallbackDomain = "www.workbuddy.ai"
)

// opsImportRequest 导入请求体。credential 里只取用得上的字段（tokenType / refreshExpiresIn 不用）。
type opsImportRequest struct {
	ImportID           string `json:"import_id"`
	CredentialRevision string `json:"credential_revision"`
	PreviousImportID   string `json:"previous_import_id"`
	Credential         struct {
		AccessToken  string `json:"accessToken"`
		RefreshToken string `json:"refreshToken"`
		ExpiresIn    int64  `json:"expiresIn"`
	} `json:"credential"`
}

// opsReceipt 导入回执：既是响应体，也是落盘格式。import_id / credential_revision 原样回传
// ——对端的 revision 是对它自己的压缩 JSON 算的哈希，这里重算一定对不上。
type opsReceipt struct {
	Protocol           string `json:"protocol"`
	ImportID           string `json:"import_id"`
	CredentialRevision string `json:"credential_revision"`
	UID                string `json:"uid"`
	State              string `json:"state"`
	Persisted          bool   `json:"persisted"`
	Loaded             bool   `json:"loaded"`
	ConfirmedAt        string `json:"confirmed_at"`
	Realm              string `json:"realm"` // 对端口径：cn / intl
}

// opsState 导入网关的运行态。mu 串行化一次导入的全程（查回执 → 落盘入池 → 记回执），
// 同一 import_id 的并发重试因此不会各导一遍。
type opsState struct {
	mu       sync.Mutex
	loaded   bool
	receipts []opsReceipt   // 按确认先后；超过 opsReceiptKeep 从头淘汰
	wg       sync.WaitGroup // 在途的导入后动作
	// followMu 导入后动作一次只跑一个号：对端可能一口气推几十个号，各自并发去打
	// 激活 / 领试用 / 查余额，在上游看来就是同一出口的批量请求。
	followMu sync.Mutex
}

// OpsHandler 导入网关入口，由外层 mux 挂在 /ops/ 下。
func (p *Panel) OpsHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /ops/accounts/import", p.opsImport)
	mux.HandleFunc("GET /ops/imports/{import_id}", p.opsImportReceipt)
	mux.HandleFunc("GET /ops/accounts/{uid}", p.opsAccount)
	mux.HandleFunc("GET /ops/pool", p.opsPool)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 密钥为空不能当「免鉴权」（VerifyBearer 对空 key 恒放行）：这组接口收的是账号凭据。
		if p.cfg.ImportKey == "" {
			writeErr(w, http.StatusServiceUnavailable, "import gateway disabled: set WB2A_IMPORT_KEY")
			return
		}
		if !httpauth.VerifyBearer(r, p.cfg.ImportKey) {
			writeErr(w, http.StatusUnauthorized, "invalid_import_key")
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// opsImport 导入一份凭据。成功 = 凭据已落盘且账号在池里，返回回执（HTTP 200）；
// 其余一律非 200，对端据此重试。
func (p *Panel) opsImport(w http.ResponseWriter, r *http.Request) {
	var req opsImportRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	at := strings.TrimSpace(req.Credential.AccessToken)
	rt := strings.TrimSpace(req.Credential.RefreshToken)
	switch {
	case strings.TrimSpace(req.ImportID) == "" || len(req.ImportID) > 128:
		writeErr(w, http.StatusBadRequest, "import_id 必填且不超过 128 字符")
		return
	case strings.TrimSpace(req.CredentialRevision) == "" || len(req.CredentialRevision) > 256:
		writeErr(w, http.StatusBadRequest, "credential_revision 必填且不超过 256 字符")
		return
	case at == "" || rt == "":
		writeErr(w, http.StatusBadRequest, "credential.accessToken 与 credential.refreshToken 必填")
		return
	}
	claims := parseOpsToken(at)
	uid := claims.sub
	// uid 要拼进文件名，口径同面板登录 / cockpit 导入（防路径穿越）。
	if !validImportUID(uid) {
		writeErr(w, http.StatusBadRequest, "accessToken 不是带合法 sub 的 JWT，取不到 uid")
		return
	}

	p.ops.mu.Lock()
	defer p.ops.mu.Unlock()
	p.opsLoadLocked()
	if prev, ok := p.opsFindLocked(req.ImportID); ok {
		if prev.UID != uid || prev.CredentialRevision != req.CredentialRevision {
			writeErr(w, http.StatusConflict, "import_id 已用于另一份凭据（uid 或 credential_revision 不同）")
			return
		}
		writeJSON(w, http.StatusOK, prev) // 同一次导入的重发：回当时那份回执，不再动账号
		return
	}

	realm, domain := opsRealm(claims.iss)
	expiresAt := claims.exp
	if expiresAt <= 0 && req.Credential.ExpiresIn > 0 {
		expiresAt = time.Now().Unix() + req.Credential.ExpiresIn
	}
	a := &auth.Auth{
		AccessToken:  at,
		RefreshToken: rt,
		ExpiresAt:    expiresAt,
		Domain:       domain,
		UID:          uid,
		FilePath:     filepath.Join(p.cfg.AuthDir, fmt.Sprintf("workbuddy-%s.json", uid)),
	}
	if _, err := auth.BackfillRealmFor(a, realm); err != nil {
		writeErr(w, http.StatusInternalServerError, "set realm: "+err.Error())
		return
	}

	// 池里已有这个号时，只在推来的令牌比池里的新才覆盖。池里的 refresh token 会被保活
	// 轮换，对端重推一份早先的凭据（它自己丢了状态、或回执文件丢了）若照单全收，就把
	// 能用的号换成一份已作废的 RT。新旧按访问令牌的过期时刻比（JWT exp 是签发方写的
	// 绝对时间，重推多少次都不变）。池里那份已被判死（禁用）时没什么可保的，直接换。
	existing := p.cfg.Pool.AuthByUID(uid)
	fresh := true
	if existing != nil {
		existing.Lock()
		curAT, curExp := existing.AccessToken, existing.ExpiresAt
		// 推来的凭据只有令牌：昵称等账号资料沿用池里的，不被空值盖掉。
		a.Nickname, a.EnterpriseID, a.DeviceToken = existing.Nickname, existing.EnterpriseID, existing.DeviceToken
		existing.Unlock()
		st, _ := p.cfg.Pool.Status(uid)
		fresh = at != curAT && (st.Disabled || expiresAt <= 0 || expiresAt > curExp)
	}
	isNew := false
	if fresh {
		if err := os.MkdirAll(p.cfg.AuthDir, 0o755); err != nil {
			writeErr(w, http.StatusInternalServerError, "mkdir auth dir: "+err.Error())
			return
		}
		var err error
		if isNew, err = p.saveLoginAuth(a); err != nil {
			writeErr(w, http.StatusInternalServerError, "save auth: "+err.Error())
			return
		}
		p.cfg.Pool.Revive(uid) // 新凭据 = 人工恢复口径（同面板登录）：清掉旧凭据留下的禁用 / 冷却
	} else if err := existing.SaveAtomic(); err != nil {
		// 不覆盖时回执仍要说 persisted：把池里现行的那份再落一次盘，说的才是实话。
		writeErr(w, http.StatusInternalServerError, "save auth: "+err.Error())
		return
	}
	acct := p.cfg.Pool.AuthByUID(uid)
	if acct == nil {
		writeErr(w, http.StatusInternalServerError, "账号未能入池（可能刚被移除），请重试")
		return
	}

	rec := opsReceipt{
		Protocol:           opsProtocol,
		ImportID:           req.ImportID,
		CredentialRevision: req.CredentialRevision,
		UID:                uid,
		State:              "confirmed",
		Persisted:          true,
		Loaded:             true,
		ConfirmedAt:        time.Now().UTC().Format(time.RFC3339),
		Realm:              "cn",
	}
	// 以池里实际那份为准（不覆盖时推来的令牌没被采用）；ResolveRealm 不受纯国内逃生门影响。
	if auth.ResolveRealm(acct.RealmStored(), acct.DomainValue()) == "global" {
		rec.Realm = "intl"
	}
	p.ops.receipts = append(p.ops.receipts, rec)
	if n := len(p.ops.receipts) - opsReceiptKeep; n > 0 {
		p.ops.receipts = append([]opsReceipt(nil), p.ops.receipts[n:]...)
	}
	if err := p.opsSaveLocked(); err != nil {
		// 账号已落盘入池，这次导入是成功的。回执没写进文件只影响重启后的查询：对端查不到
		// 会重推，届时令牌与池里相同，走上面「不覆盖」的分支，结果一样。
		log.Printf("WARN: panel: ops import 回执落盘失败 import_id=%s: %v", req.ImportID, err)
	}
	log.Printf("panel: ops import uid=%s realm=%s import_id=%s previous_import_id=%q 新号=%v 采用新凭据=%v",
		uid, rec.Realm, req.ImportID, req.PreviousImportID, isNew, fresh)

	if fresh {
		// 激活 / 领试用 / 签到 / 查余额每号要打几次上游，放到回执之后做，不占对端的超时。
		ia := importAcct{a: a, src: "ops", uid: uid, realm: realm, isNew: isNew}
		p.ops.wg.Add(1)
		go func() {
			defer p.ops.wg.Done()
			p.ops.followMu.Lock()
			defer p.ops.followMu.Unlock()
			p.importFollowUp(ia)
		}()
	}
	writeJSON(w, http.StatusOK, rec)
}

// opsImportReceipt 按 import_id 取回当时的回执；没收到过 → 404。
func (p *Panel) opsImportReceipt(w http.ResponseWriter, r *http.Request) {
	p.ops.mu.Lock()
	p.opsLoadLocked()
	rec, ok := p.opsFindLocked(r.PathValue("import_id"))
	p.ops.mu.Unlock()
	if !ok {
		writeErr(w, http.StatusNotFound, "import_id not found")
		return
	}
	writeJSON(w, http.StatusOK, rec)
}

// opsAccount 账号当前状态（排障用）：是否在池、令牌过期时刻、池状态。不回传任何令牌。
func (p *Panel) opsAccount(w http.ResponseWriter, r *http.Request) {
	uid := r.PathValue("uid")
	st, ok := p.cfg.Pool.Status(uid)
	a := p.cfg.Pool.AuthByUID(uid)
	if !ok || a == nil {
		writeErr(w, http.StatusNotFound, "account not in pool")
		return
	}
	a.Lock()
	exp := a.ExpiresAt
	a.Unlock()
	out := map[string]any{"in_pool": true, "status": st}
	if exp > 0 {
		out["token_expires_at"] = time.Unix(exp, 0).UTC().Format(time.RFC3339)
	}
	writeJSON(w, http.StatusOK, out)
}

// opsPool 账号池此刻的可用情况：国内（cn）/ 国际（intl）/ 全池（all）各有多少号、多少
// 可用、剩余多少积分。推送方据此判断要不要补号。数字与面板首页「账号池概况」是同一份
// 统计（summarizePool），域名用对端的口径（同回执的 realm：cn / intl）。
func (p *Panel) opsPool(w http.ResponseWriter, r *http.Request) {
	now := time.Now()
	s := summarizePool(p.cfg.Pool.List(), now)
	writeJSON(w, http.StatusOK, map[string]any{
		"protocol":     opsProtocol,
		"generated_at": now.UTC().Format(time.RFC3339),
		"cn":           s.CN,
		"intl":         s.Global,
		"all":          s.All,
	})
}

// opsLoadLocked 首次用到时从文件载入回执。读不出来就从空开始并打 WARN：回执只是重试的
// 捷径，丢了的后果是对端重推一次（重推是幂等的）。调用方持 p.ops.mu。
func (p *Panel) opsLoadLocked() {
	if p.ops.loaded {
		return
	}
	p.ops.loaded = true
	if p.cfg.ImportReceiptFile == "" {
		return
	}
	raw, err := safefile.Read(p.cfg.ImportReceiptFile, nil)
	if err == nil {
		err = json.Unmarshal(raw, &p.ops.receipts)
	}
	if err != nil {
		p.ops.receipts = nil // 解到一半失败时不留半截数据
		if !os.IsNotExist(err) {
			log.Printf("WARN: panel: ops import 回执文件读不出来，从空开始: %v", err)
		}
	}
}

// opsSaveLocked 把回执整份写回文件。调用方持 p.ops.mu。
func (p *Panel) opsSaveLocked() error {
	if p.cfg.ImportReceiptFile == "" {
		return nil
	}
	raw, err := json.Marshal(p.ops.receipts)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p.cfg.ImportReceiptFile), 0o755); err != nil {
		return err
	}
	return safefile.WriteKeep(p.cfg.ImportReceiptFile, raw, 0o600)
}

// opsFindLocked 按 import_id 找回执（新的在后，从后往前找）。调用方持 p.ops.mu。
func (p *Panel) opsFindLocked(importID string) (opsReceipt, bool) {
	for i := len(p.ops.receipts) - 1; i >= 0; i-- {
		if p.ops.receipts[i].ImportID == importID {
			return p.ops.receipts[i], true
		}
	}
	return opsReceipt{}, false
}

// opsTokenClaims accessToken（JWT）payload 里导入用得上的声明，取不到的留零值。
type opsTokenClaims struct {
	sub, iss string
	exp      int64
}

// parseOpsToken 解出 JWT payload 的 sub / iss / exp。不验签：令牌真假由上游判，这里只是
// 读出「这是谁的令牌、哪个站点签发、何时过期」。
func parseOpsToken(token string) (c opsTokenClaims) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return c
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return c
	}
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return c
	}
	c.sub, _ = m["sub"].(string)
	c.iss, _ = m["iss"].(string)
	if exp, ok := m["exp"].(float64); ok {
		c.exp = int64(exp)
	}
	return c
}

// opsRealm 按令牌签发域（iss）判账号归国内还是国际，以及落盘的 domain。请求体里没有站点
// 信息，iss 是唯一线索：
//
//   - 国际域（workbuddy.ai / codebuddy.ai 家族）→ global，domain 归一成该站点的 www 主机
//     （上游 base 按 domain 选，见 upstream.globalChatBase）
//   - 国内域（tencent.com / codebuddy.cn / workbuddy.cn 家族）→ cn
//   - 没有 iss 或认不出 → 国际版 opsFallbackDomain
func opsRealm(iss string) (realm, domain string) {
	host := strings.ToLower(strings.TrimSpace(iss))
	if u, err := url.Parse(host); err == nil && u.Hostname() != "" {
		host = u.Hostname()
	}
	if base := loginsite.BaseForDomain(host); base != "" {
		return "global", strings.TrimPrefix(base, "https://")
	}
	for _, cn := range []string{"tencent.com", "codebuddy.cn", "workbuddy.cn"} {
		if host == cn || strings.HasSuffix(host, "."+cn) {
			return "cn", ""
		}
	}
	return "global", opsFallbackDomain
}
