package panel

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/pool"
	"github.com/misakano7545/workbuddy2api-panel/internal/usage"
)

// TestAppJSUsageModelsTable 「模型用量」表：一行一个（域, 模型），用量、缓存命中率、积分、
// 积分 / 小时、积分 / 1M Token 同行。没有积分样本的行三列积分都是 —（没观测到 ≠ 没消耗）。
func TestAppJSUsageModelsTable(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; usage models table test skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const assert = require('assert');
const src = fs.readFileSync(process.argv[2], 'utf8');
const cut = (a, b) => { const s = src.indexOf(a), e = src.indexOf(b); assert.ok(s >= 0 && e > s, a + ' → ' + b); return src.slice(s, e); };
const els = {};
const ctx = { Number, String, Math, RegExp, isNaN,
  $: id => (els[id] || (els[id] = { innerHTML: '', textContent: '' })) };
vm.createContext(ctx);
vm.runInContext(
  cut('function esc(', 'function ago(') +
  cut('function fmtTok(n)', 'function usStat(') +
  cut('function usMixBar(', '/* usPct ') +
  cut('/* renderUsageModels', '/* 积分扣除：') +
  cut('function fmtHit(', '/* warmUsageModelRates') +
  '\nthis.renderUsageModels = renderUsageModels;', ctx);

ctx.renderUsageModels({ window_hours: 19.5, by_realm_model: [
  { realm: 'global', model: 'deepseek-v4.1', requests: 1200, errors: 3,
    prompt_tokens: 900000, completion_tokens: 100000, total_tokens: 1000000,
    cache_hit_tokens: 720000, cache_miss_tokens: 80000,
    credits: 39, credit_samples: 1100, credit_tokens: 975000, credits_per_1m_tokens: 40, credits_per_hour: 2 },
  { realm: 'cn', model: '<b>glm</b>', requests: 5, errors: 0,
    prompt_tokens: 100, completion_tokens: 20, total_tokens: 120,
    cache_hit_tokens: 0, cache_miss_tokens: 0,
    credits: 0, credit_samples: 0, credit_tokens: 0, credits_per_1m_tokens: 0, credits_per_hour: 0 },
] });
const rows = els.usModelBody.innerHTML.split('</tr>').filter(Boolean);
assert.strictEqual(rows.length, 2, els.usModelBody.innerHTML);
const cells = r => r.split('</td>').map(c => c.replace(/<[^>]*>/g, '').trim());
// 列：色条 | 模型 | 域 | 请求 | 失败 | Prompt | Completion | 合计 | 缓存命中率 | 积分 | 积分/小时 | 积分/1M
assert.deepStrictEqual(cells(rows[0]).slice(1, 12),
  ['deepseek-v4.1', '国际', '1.2k', '3', '900.0k', '100.0k', '1.00M', '90%', '39', '2', '40 / 1M'], rows[0]);
assert.deepStrictEqual(cells(rows[1]).slice(2, 12),
  ['国内', '5', '—', '100', '20', '120', '—', '—', '—', '—'], rows[1]);
assert.ok(rows[1].includes('&lt;b&gt;glm&lt;/b&gt;'), '模型名必须转义: ' + rows[1]);
assert.strictEqual(els.usModelNote.textContent, '2 个模型 · 积分 / 小时 = 范围内积分 ÷ 19.5 小时');

// 空范围：占位行跨满 12 列，说明里不写分母。
ctx.renderUsageModels({});
assert.ok(els.usModelBody.innerHTML.includes('colspan="12"') && els.usModelBody.innerHTML.includes('没有请求'), els.usModelBody.innerHTML);
assert.strictEqual(els.usModelNote.textContent, '0 个模型');
console.log('usage models table passed');`
	path := filepath.Join(t.TempDir(), "usmodels.cjs")
	if err := os.WriteFile(path, []byte(script), 0600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(node, path, "app.js").CombinedOutput(); err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
}

// TestAppJSTimeRangeYesterday 「昨天」= 昨天 00:00 → 23:59:59（浏览器本地时区）。
// 上界落在昨天之内：服务端按「桶起点 ≤ to」入窗，发今天 00:00 会多算今天第一个小时。
func TestAppJSTimeRangeYesterday(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; yesterday range test skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const assert = require('assert');
const src = fs.readFileSync(process.argv[2], 'utf8');
const start = src.indexOf('const TRANGE_PRESETS'), end = src.indexOf('function rateLimitMeta');
assert.ok(start >= 0 && end > start, 'trange helpers not found');
const host = { innerHTML: '' };
const ctx = { Date, Number, String, Math, Map, Array, Object, isNaN, URLSearchParams,
  $: () => host, esc: s => String(s == null ? '' : s) };
vm.createContext(ctx);
vm.runInContext("'use strict';\n" + src.slice(start, end) +
  '\nthis.trangeState=trangeState; this.trangeQuery=trangeQuery; this.trangeLabel=trangeLabel; this.presets=TRANGE_PRESETS;', ctx);
const midnight = new Date(); midnight.setHours(0, 0, 0, 0);
const yesterday = new Date(midnight); yesterday.setDate(yesterday.getDate() - 1);
const sec = d => Math.floor(d.getTime() / 1000);
ctx.trangeState('t').preset = 'yesterday';
for (const rolling of [true, false]) { // 用量（rolling）与请求记录（非 rolling）同一口径
  const q = ctx.trangeQuery('t', rolling);
  assert.strictEqual(q.toString(), 'from=' + sec(yesterday) + '&to=' + (sec(midnight) - 1), 'rolling=' + rolling);
}
assert.strictEqual(ctx.trangeLabel('t'), '昨天');
const order = ctx.presets.map(p => p[0]);
assert.ok(order.indexOf('today') < order.indexOf('yesterday') && order.indexOf('yesterday') < order.indexOf('24'),
  '预设顺序应为 今天 → 昨天 → 近 24 小时: ' + order);
console.log('yesterday range passed');`
	path := filepath.Join(t.TempDir(), "yesterday.cjs")
	if err := os.WriteFile(path, []byte(script), 0600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(node, path, "app.js").CombinedOutput(); err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
}

// 接线：表格容器在页面里、renderUsage 会填它、用量页默认范围是「今天」。
// 三处任何一处断了都不会报错，只是表空着或默认仍是近 3 天。
func TestUsageModelsWiring(t *testing.T) {
	html, err := os.ReadFile("index.html")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`id="usModelBody"`, `id="usModelNote"`} {
		if !strings.Contains(string(html), want) {
			t.Errorf("index.html 缺 %s", want)
		}
	}
	js, err := os.ReadFile("app.js")
	if err != nil {
		t.Fatal(err)
	}
	src := string(js)
	start, end := strings.Index(src, "function renderUsage(d)"), strings.Index(src, "// 维度切换 / 排序控件。")
	if start < 0 || end < start || !strings.Contains(src[start:end], "renderUsageModels(usageData)") {
		t.Errorf("renderUsage 没有调用 renderUsageModels(usageData)")
	}
	if !strings.Contains(src, "trangeBind('usRange', loadUsage, 'today')") {
		t.Errorf("用量页的时间范围应默认「今天」")
	}
}

// /panel/api/usage 要把「模型用量」表用到的字段按这些名字透出：前端按名取值，
// 名字漂了不会报错，只会整列变成 —。
func TestUsageHandlerExposesModelRows(t *testing.T) {
	rec := usage.New("")
	now := time.Now()
	rec.Add(now, "global", "u1", "m1", usage.Delta{
		PromptTokens: 80, HasPromptTokens: true, CompletionTokens: 20, HasCompletion: true,
		CacheHitTokens: 60, CacheMissTokens: 20, HasCache: true, Credit: 3, HasCredit: true,
	}, true)
	p := New(Config{Version: "test", Usage: rec, Pool: pool.New("")})

	rr := httptest.NewRecorder()
	p.ServeHTTP(rr, httptest.NewRequest("GET", "/panel/api/usage?hours=24", nil))
	var d struct {
		WindowHours float64 `json:"window_hours"`
		Rows        []struct {
			Realm          string  `json:"realm"`
			Model          string  `json:"model"`
			Requests       int64   `json:"requests"`
			TotalTokens    int64   `json:"total_tokens"`
			CacheHitRate   float64 `json:"cache_hit_rate"`
			Credits        float64 `json:"credits"`
			CreditSamples  int64   `json:"credit_samples"`
			CreditsPerHour float64 `json:"credits_per_hour"`
		} `json:"by_realm_model"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &d); err != nil {
		t.Fatalf("code=%d err=%v body=%s", rr.Code, err, rr.Body)
	}
	if len(d.Rows) != 1 {
		t.Fatalf("by_realm_model = %+v, want 1 行", d.Rows)
	}
	x := d.Rows[0]
	if x.Realm != "global" || x.Model != "m1" || x.Requests != 1 || x.TotalTokens != 100 ||
		x.CacheHitRate != 75 || x.Credits != 3 || x.CreditSamples != 1 {
		t.Errorf("行内容不符: %+v", x)
	}
	// 数据才开始不到一小时：分母按 1 小时，速率 = 3 / 1。
	if d.WindowHours != 1 || x.CreditsPerHour != 3 {
		t.Errorf("window_hours=%v credits_per_hour=%v，want 1 / 3", d.WindowHours, x.CreditsPerHour)
	}
}
