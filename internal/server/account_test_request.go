package server

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
	"github.com/misakano7545/workbuddy2api-panel/internal/logfmt"
	"github.com/misakano7545/workbuddy2api-panel/internal/pool"
	"github.com/misakano7545/workbuddy2api-panel/internal/reqlog"
	"github.com/misakano7545/workbuddy2api-panel/internal/upstream"
	"github.com/misakano7545/workbuddy2api-panel/internal/usage"
)

// AccountTestResult reports the outcome of the actual upstream attempt.
type AccountTestResult struct {
	OK        bool   `json:"ok"`
	Status    int    `json:"status"`
	Model     string `json:"model"`
	Message   string `json:"message"`
	Reply     string `json:"reply,omitempty"`
	LatencyMS int64  `json:"latency_ms"`
}

// TestAccount sends one chat request on the selected account. It does not enter
// the normal rotation, fallback or continuation paths. An explicit test can
// check an account/model during cooldown, but still observes admission guards.
func (h *Handler) TestAccount(ctx context.Context, uid, model, prompt string) (res AccountTestResult, err error) {
	model = strings.TrimSpace(model)
	if model == "" || utf8.RuneCountInString(model) > 200 || strings.TrimSpace(prompt) == "" || utf8.RuneCountInString(prompt) > 2000 {
		return res, errors.New("请填写模型 ID（最多 200 字符）和测试内容（最多 2000 字符）")
	}
	p := h.cfg.Pool
	if p == nil || h.cfg.Upstream == nil {
		return res, errors.New("账号测试未启用")
	}
	acct := p.AuthByUID(uid)
	if acct == nil {
		return res, errors.New("账号已不在池中")
	}
	token := acct.AccessTokenValue()
	realm := acct.Realm()
	if auth.ResolveRealm(acct.RealmStored(), acct.DomainValue()) == "global" &&
		(realm != "global" || !h.cfg.GlobalEnabled || !h.cfg.Upstream.GlobalEnabled) {
		return res, errors.New("国际版路由已关闭")
	}
	if prefix, bare := upstream.SplitRealmPrefix(model); bare != model {
		if prefix != realm || strings.TrimSpace(bare) == "" {
			return res, errors.New("测试模型与账号所属域不匹配")
		}
		model = strings.TrimSpace(bare)
	}
	if !h.allowedModel(realm, model) || h.hiddenModel(realm, model) || p.RuleBlocked(uid, model) {
		return res, errors.New("当前模型规则不允许此账号调用该模型")
	}
	if h.RestrictionHold() > 0 && h.restrict.remaining(realm) > 0 {
		return res, errors.New("所在域触发了封号潮保护，请等待保护结束后再测试")
	}
	if why := p.WindowProbeBlocked(uid, model); why != "" {
		return res, errors.New(why)
	}
	if d := h.cfg.ModelLimits.Decide(realm, model); d.Action != "" {
		return res, errors.New("所选模型触及网关限额，请等待额度恢复后再测试")
	}
	if ok, _ := h.budget.admit(); !ok {
		return res, errors.New("网关积分预算保护已生效，请稍后再试")
	}
	lease := p.AcquireAccountTest(acct, token)
	if lease == nil {
		return res, errors.New("账号状态、凭证或在途请求已变化，请稍后再试")
	}
	defer lease.Close()

	body, err := json.Marshal(map[string]any{
		"model":      model,
		"messages":   []map[string]string{{"role": "user", "content": prompt}},
		"stream":     true,
		"max_tokens": 128,
	})
	if err != nil {
		return res, err
	}

	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	start := time.Now()
	res.Model = model
	h.cfg.RequestLog.Begin()
	var stats *chatStatsReader
	var apply func()
	defer func() {
		res.LatencyMS = max(time.Since(start).Milliseconds(), 1)
		h.finishAccountTest(lease, acct, realm, &res, stats, start, apply)
	}()

	rc, status, raw, callErr := h.cfg.Upstream.ChatStreamContext(ctx, acct, body, "",
		upstream.ChatMeta{AgentType: upstream.AgentTypeAuxiliary}, nil)
	if rc != nil {
		defer rc.Close()
	}
	if status >= 400 {
		var ue *upstream.Error
		kind := upstream.Classify(status, string(raw))
		if errors.As(callErr, &ue) {
			kind = ue.Kind
		}
		res.Status = status
		apply = func() {
			res.Message = h.accountTestRejected(acct, model, kind, status, string(raw), ue)
		}
		return res, nil
	}
	if callErr != nil || rc == nil || status < 200 || status >= 300 {
		res.Status, res.Message = http.StatusBadGateway, "未能收到上游响应，请检查网络与代理配置"
		if ctx.Err() != nil {
			res.Status, res.Message = http.StatusGatewayTimeout, "测试请求已超时或取消"
		}
		return res, nil
	}

	stats = newChatStatsReaderSince(rc, start)
	reply, failed, streamErr := readAccountTestStream(stats)
	if failed != "" {
		kind := upstream.FrameKind(failed)
		if kind == upstream.ErrNone || kind == upstream.ErrClient {
			kind = upstream.Classify(http.StatusBadRequest, failed)
		}
		res.Status = accountTestFrameStatus(kind)
		apply = func() {
			res.Message = h.accountTestRejected(acct, model, kind, res.Status, failed, nil)
		}
		return res, nil
	}
	if streamErr != nil {
		res.Status, res.Message = http.StatusBadGateway, "上游响应未完整结束"
		if ctx.Err() != nil {
			res.Status, res.Message = http.StatusGatewayTimeout, "测试请求已超时或取消"
		}
		return res, nil
	}

	res.OK, res.Status = true, http.StatusOK
	apply = func() {
		// NoteSuccess resets failure counters and never clears a hard-disabled flag.
		p.NoteSuccess(uid)
		p.BlockModelClear(uid, model)
		if _, percent, reset, ok := stats.Quota(); ok {
			p.NoteModelQuota(uid, model, percent, reset)
		}
		res.Message = "测试成功"
		res.Reply = cleanAccountTestText(acct, reply, 400)
		if res.Reply == "" {
			res.Message = "测试成功，上游未返回正文"
		}
	}
	return res, nil
}

func accountTestFrameStatus(kind upstream.ErrKind) int {
	switch kind {
	case upstream.ErrSoftRate, upstream.ErrUpstreamBusy:
		return http.StatusTooManyRequests
	case upstream.ErrHardCredit:
		return http.StatusPaymentRequired
	case upstream.ErrAccountFault, upstream.ErrWafBlock:
		return http.StatusForbidden
	case upstream.ErrSessionDead:
		return http.StatusUnauthorized
	case upstream.ErrServer, upstream.ErrNone:
		return http.StatusBadGateway
	default:
		return http.StatusBadRequest
	}
}

func (h *Handler) accountTestRejected(acct *auth.Auth, model string, kind upstream.ErrKind, status int, raw string, ue *upstream.Error) string {
	if kind == upstream.ErrSessionDead && ue != nil && upstream.IsGatewayUnauthorized(status, raw) {
		// An ambiguous gateway 401 needs another network round trip to verify.
		// This single-attempt test only cools down the account briefly.
		h.cfg.Pool.CooldownSoftRate(acct.UID, jitterDur(wafCooldownBase), time.Time{}, "gateway 401 (account test, unverified)")
	} else {
		h.applyErrorPolicy(acct.UID, kind, raw, model, ue)
		h.noteRestriction(acct, kind, raw)
	}
	detail := cleanAccountTestText(acct, raw, 350)
	if detail == "" || strings.HasPrefix(detail, "<") {
		detail = http.StatusText(status)
	}
	return fmt.Sprintf("上游拒绝请求（%d）：%s", status, detail)
}

func cleanAccountTestText(acct *auth.Auth, text string, limit int) string {
	for _, credential := range []string{acct.AccessTokenValue(), acct.RefreshTokenValue()} {
		if credential != "" {
			text = strings.ReplaceAll(text, credential, "[redacted]")
		}
	}
	return logfmt.Truncate(text, limit)
}

// readAccountTestStream looks for errors throughout the stream, including
// responses that report HTTP 200 and then place an error after a role-only frame.
func readAccountTestStream(r io.Reader) (reply, rejected string, err error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 4096), 1<<20)
	var text strings.Builder
	done, finish := false, false
	for sc.Scan() {
		payload, data := strings.CutPrefix(sc.Text(), "data:")
		if !data {
			continue
		}
		payload = strings.TrimSpace(payload)
		if payload == "[DONE]" {
			done = true
			break
		}
		parts := []string{payload}
		if !json.Valid([]byte(payload)) {
			parts = upstream.SplitConcatenatedJSON(payload)
		}
		for _, part := range parts {
			var frame map[string]any
			if json.Unmarshal([]byte(part), &frame) != nil {
				continue
			}
			if _, failed := frame["error"]; failed {
				return "", part, nil
			}
			if _, _, failed := upstream.StreamErrorFrame(frame); failed {
				return "", part, nil
			}
			choices, _ := frame["choices"].([]any)
			for _, c := range choices {
				choice, ok := c.(map[string]any)
				if !ok {
					continue
				}
				if reason, _ := choice["finish_reason"].(string); reason != "" {
					finish = true
				}
				delta, ok := choice["delta"].(map[string]any)
				if !ok {
					delta, _ = choice["message"].(map[string]any)
				}
				if content, _ := delta["content"].(string); text.Len() < 400 && content != "" {
					text.WriteString(content)
				}
			}
		}
	}
	if err := sc.Err(); err != nil {
		return "", "", err
	}
	if !finish && (!done || text.Len() == 0) {
		return "", "", io.ErrUnexpectedEOF
	}
	return text.String(), "", nil
}

func (h *Handler) finishAccountTest(lease *pool.AccountTestLease, acct *auth.Auth, realm string, res *AccountTestResult, stats *chatStatsReader, start time.Time, apply func()) {
	var delta pool.TokenUsageDelta
	var ttfb time.Duration
	if stats != nil {
		delta = stats.Usage()
		ttfb = stats.TTFB()
		credit, hasCredit := stats.Credit()
		total, hasTotal := stats.TotalTokens()
		delta.HasCredit = validUsageCost(credit, hasCredit, total, hasTotal)
		h.budget.add(credit, delta.HasCredit)
	}
	delta.Model, delta.HasLatencyMs, delta.LatencyMs = res.Model, true, res.LatencyMS
	if !lease.ApplyIfCurrent(func() {
		if apply != nil {
			apply()
		}
		if delta.HasCredit {
			h.cfg.Pool.NoteModelCost(acct.UID, res.Model, delta.Credit, int(delta.TotalTokens))
		}
		h.cfg.Pool.RecordTokenUsage(acct.UID, delta)
		if h.cfg.Usage != nil {
			h.cfg.Usage.Add(time.Now(), realm, acct.UID, res.Model, usage.Delta{
				PromptTokens:     delta.PromptTokens,
				HasPromptTokens:  delta.HasPromptTokens,
				CompletionTokens: delta.CompletionTokens,
				HasCompletion:    delta.HasCompletionTokens,
				TotalTokens:      delta.TotalTokens,
				HasTotal:         delta.HasTotalTokens,
				Credit:           delta.Credit,
				HasCredit:        delta.HasCredit,
				ModelRate:        h.cfg.Upstream.ModelRate(realm, res.Model),
				LatencyMs:        res.LatencyMS,
				HasLatency:       true,
				CacheHitTokens:   delta.CacheHitTokens,
				CacheMissTokens:  delta.CacheMissTokens,
				HasCache:         delta.HasCacheTokens,
			}, res.OK)
		}
	}) {
		res.OK, res.Status, res.Reply = false, http.StatusConflict, ""
		res.Message = "测试期间账号凭证发生变化，结果未写入账号状态，请重新测试"
	}
	if h.cfg.RequestLog != nil {
		outcome := reqlog.OutcomeHTTPError
		if res.OK {
			outcome = reqlog.OutcomeSuccess
		}
		h.cfg.RequestLog.Record(reqlog.Event{
			Time: start, RequestID: reqlog.NewRequestID(), Path: "/panel/api/accounts/test",
			Account: logfmt.Label(acct.UID, ""), Realm: realm, Model: res.Model,
			Attempts: 1, Status: res.Status, OK: res.OK, Outcome: outcome, DurationMs: res.LatencyMS,
			TTFBMs: ttfb.Milliseconds(), PromptTokens: delta.PromptTokens, CompletionTokens: delta.CompletionTokens,
			TotalTokens: delta.TotalTokens, Credit: delta.Credit, HasCredit: delta.HasCredit,
		})
	}
}
