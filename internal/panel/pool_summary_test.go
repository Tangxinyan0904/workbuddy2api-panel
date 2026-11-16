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

	"github.com/misakano7545/workbuddy2api-panel/internal/auth"
	"github.com/misakano7545/workbuddy2api-panel/internal/pool"
)

// 账号池概况：国内 / 国际分开数账号数、各状态账号数与积分。每个账号只进一列，
// 归哪一列与账号表那一行的状态标签同序（禁用 > 暂停 > 冷却 > 保留积分 > 疑似失效 > 可用）。
// 面板首页与 GET /ops/pool 都用这一份统计。
func TestSummarizePool(t *testing.T) {
	now := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)
	later, past := now.Add(time.Hour), now.Add(-time.Hour)
	list := []pool.Status{
		// 国内：可用 2（含没写 realm 的老号、降权已过期的号）/ 保留积分 1 / 冷却 1 / 禁用 1
		{UID: "c1", Realm: "cn", Credits: 100, CreditsTotal: 500},
		{UID: "c2", Credits: 40, CreditsTotal: 500, DegradeUntil: past},
		{UID: "c3", Realm: "cn", Credits: 5, CreditsTotal: 500, ReserveBlocked: true},
		{UID: "c4", Realm: "cn", Credits: 0, CreditsTotal: 500, Cooling: true, ReserveBlocked: true},
		// 禁用号：池子对它的 Credits / CreditsTotal 一律报 0，真实快照在 CreditsRaw（不进合计）。
		{UID: "c5", Realm: "cn", CreditsRaw: 7, Disabled: true, Paused: true, Cooling: true},
		// 国际：可用 2（其中一个企业不限量，不进积分）/ 冷却 2（熔断、连败降权）/ 疑似失效 1 / 暂停 1
		{UID: "g1", Realm: "global", Credits: 50, CreditsTotal: 200},
		{UID: "g2", Realm: "global", Credits: 10, CreditsTotal: 200, Cooling: true},
		{UID: "g3", Realm: "global", Credits: 10, CreditsTotal: 200, DegradeUntil: later},
		{UID: "g4", Realm: "global", Credits: 10, CreditsTotal: 200, SessionDeadFails: 2},
		{UID: "g5", Realm: "global", Credits: 10, CreditsTotal: 200, Paused: true, ReserveBlocked: true},
		{UID: "g6", Realm: "global", Credits: 99999, CreditsTotal: -1},
	}
	got := summarizePool(list, now)
	want := poolSummary{
		CN: realmSummary{Total: 5, Available: 2, Reserve: 1, Cooling: 1, Disabled: 1,
			Credits: 145, CreditsTotal: 2000, AvailableCredits: 140},
		Global: realmSummary{Total: 6, Available: 2, Cooling: 2, Suspect: 1, Paused: 1,
			Credits: 90, CreditsTotal: 1000, AvailableCredits: 50},
		All: realmSummary{Total: 11, Available: 4, Reserve: 1, Cooling: 3, Suspect: 1, Paused: 1, Disabled: 1,
			Credits: 235, CreditsTotal: 3000, AvailableCredits: 190},
	}
	if got != want {
		t.Fatalf("summarizePool 不符\n got %+v\nwant %+v", got, want)
	}
	// 每个账号恰好进一列：各状态之和 = 账号数。
	for name, r := range map[string]realmSummary{"cn": got.CN, "global": got.Global, "all": got.All} {
		if sum := r.Available + r.Reserve + r.Cooling + r.Suspect + r.Paused + r.Disabled; sum != r.Total {
			t.Errorf("%s: 各状态之和 %d != 账号数 %d", name, sum, r.Total)
		}
	}
	if empty := summarizePool(nil, now); empty != (poolSummary{}) {
		t.Errorf("空池应全 0: %+v", empty)
	}
}

// TestAppJSPoolSummary 概况表的渲染：三行（国内版 / 国际版 / 合计），非零才上色，
// 积分是「剩余 / 总额」。数字来自 overview 的 pool_summary，前端不再自己数。
func TestAppJSPoolSummary(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; pool summary test skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const assert = require('assert');
const src = fs.readFileSync(process.argv[2], 'utf8');
const start = src.indexOf('function renderPoolSummary('), end = src.indexOf('function renderAccounts(');
assert.ok(start >= 0 && end > start, 'renderPoolSummary not found');
const body = { innerHTML: '' };
const ctx = { Number,
  $: id => (id === 'sumBody' ? body : null),
  setHTML: (el, html) => { el.innerHTML = html; } };
vm.createContext(ctx);
vm.runInContext(src.slice(start, end) + '\nthis.renderPoolSummary = renderPoolSummary;', ctx);

ctx.renderPoolSummary({ pool_summary: {
  cn: { total: 5, available: 2, reserve: 1, cooling: 1, suspect: 0, paused: 0, disabled: 1, credits: 152, credits_total: 2500 },
  global: { total: 6, available: 2, reserve: 0, cooling: 2, suspect: 1, paused: 1, disabled: 0, credits: 90, credits_total: 1000 },
  all: { total: 11, available: 4, reserve: 1, cooling: 3, suspect: 1, paused: 1, disabled: 1, credits: 242, credits_total: 3500 },
} });
const rows = body.innerHTML.split('</tr>').filter(Boolean);
assert.strictEqual(rows.length, 3, body.innerHTML);
const cells = r => r.split('</td>').map(c => c.replace(/<[^>]*>/g, '').trim()).filter(Boolean);
// 列：域 | 账号数 | 可用 | 保留积分 | 冷却中 | 疑似失效 | 已暂停选号 | 已禁用 | 积分剩余 / 总额
assert.deepStrictEqual(cells(rows[0]), ['国内版', '5', '2', '1', '1', '0', '0', '1', '152 / 2500'], rows[0]);
assert.deepStrictEqual(cells(rows[1]), ['国际版', '6', '2', '0', '2', '1', '1', '0', '90 / 1000'], rows[1]);
assert.deepStrictEqual(cells(rows[2]), ['合计', '11', '4', '1', '3', '1', '1', '1', '242 / 3500'], rows[2]);
assert.ok(rows[2].includes('class="all"'), rows[2]);
assert.ok(rows[0].includes('class="num good">2<') && rows[0].includes('class="num bad">1<') && rows[0].includes('class="num zero">0<'), rows[0]);

// 响应里没有 pool_summary（或某一行缺失）：三行全 0，不抛异常。
ctx.renderPoolSummary({});
const blank = body.innerHTML.split('</tr>').filter(Boolean);
assert.strictEqual(blank.length, 3);
assert.deepStrictEqual(cells(blank[2]), ['合计', '0', '0', '0', '0', '0', '0', '0', '0']);
console.log('pool summary passed');`
	path := filepath.Join(t.TempDir(), "poolsum.cjs")
	if err := os.WriteFile(path, []byte(script), 0600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(node, path, "app.js").CombinedOutput(); err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
}

// 接线：概况表的容器在页面里，loadOverview 每轮把响应交给 renderPoolSummary，
// overview 把 pool_summary 按这些字段名透出。少了任何一头，表就永远是空的或全 0。
func TestPoolSummaryWiredIntoOverview(t *testing.T) {
	html, err := os.ReadFile("index.html")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`id="sumBody"`, `id="sSticky"`} {
		if !strings.Contains(string(html), want) {
			t.Errorf("index.html 缺 %s", want)
		}
	}
	js, err := os.ReadFile("app.js")
	if err != nil {
		t.Fatal(err)
	}
	src := string(js)
	start := strings.Index(src, "async function loadOverview(")
	end := strings.Index(src, "$('accBody').addEventListener")
	if start < 0 || end < start || !strings.Contains(src[start:end], "renderPoolSummary(d)") {
		t.Errorf("loadOverview 没有调用 renderPoolSummary(d)")
	}

	p := pool.New("")
	p.Add(&auth.Auth{UID: "u1", AccessToken: "at1"})
	p.Add(&auth.Auth{UID: "u2", AccessToken: "at2"})
	p.Disable("u2", "test")
	rec := httptest.NewRecorder()
	New(Config{Version: "test", Pool: p}).ServeHTTP(rec, httptest.NewRequest("GET", "/panel/api/overview", nil))
	var d struct {
		Summary map[string]map[string]int64 `json:"pool_summary"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil {
		t.Fatalf("overview: %v", err)
	}
	cn := d.Summary["cn"]
	if cn["total"] != 2 || cn["available"] != 1 || cn["disabled"] != 1 || d.Summary["all"]["total"] != 2 || d.Summary["global"]["total"] != 0 {
		t.Errorf("overview.pool_summary = %+v，want cn 2 个（1 可用 / 1 禁用）", d.Summary)
	}
	for _, k := range []string{"total", "available", "reserve", "cooling", "suspect", "paused", "disabled", "credits", "credits_total", "available_credits"} {
		if _, ok := cn[k]; !ok {
			t.Errorf("pool_summary 行缺字段 %q", k)
		}
	}
}
