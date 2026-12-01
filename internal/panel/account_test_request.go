package panel

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"unicode/utf8"
)

func (p *Panel) accountTestRequest(w http.ResponseWriter, r *http.Request) {
	var origin http.CrossOriginProtection
	if err := origin.Check(r); err != nil {
		writeErr(w, http.StatusForbidden, "不允许跨站发起账号测试")
		return
	}
	if p.cfg.TestAccount == nil {
		writeErr(w, http.StatusServiceUnavailable, "账号测试未启用")
		return
	}
	var req struct {
		Model  string `json:"model"`
		Prompt string `json:"prompt"`
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 32<<10))
	if err != nil || json.Unmarshal(body, &req) != nil {
		writeErr(w, http.StatusBadRequest, "测试参数必须是有效 JSON，且不超过 32 KiB")
		return
	}
	req.Model = strings.TrimSpace(req.Model)
	req.Prompt = strings.TrimSpace(req.Prompt)
	if req.Model == "" {
		req.Model = "deepseek-v4.1-flash"
	}
	if req.Prompt == "" {
		req.Prompt = "hi"
	}
	if utf8.RuneCountInString(req.Model) > 200 || utf8.RuneCountInString(req.Prompt) > 2000 {
		writeErr(w, http.StatusBadRequest, "测试模型最多 200 字符，测试内容最多 2000 字符")
		return
	}

	uid := r.PathValue("uid")
	if !p.tryLockAccount(uid) {
		writeErr(w, http.StatusConflict, "该账号正在执行测试或其他任务")
		return
	}
	defer p.unlockAccount(uid)
	result, err := p.cfg.TestAccount(r.Context(), uid, req.Model, req.Prompt)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, result)
}
