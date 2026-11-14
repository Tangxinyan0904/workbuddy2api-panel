package panel

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestAppJSPoolSummary 账号池概况：国内 / 国际分开数账号数、各状态账号数与积分。
//
// 每个账号只进一列，归哪一列与账号表那一行的状态标签同序
// （禁用 > 暂停 > 冷却 > 保留积分 > 疑似失效 > 可用）。后端全绿不代表这张表对：
// 它完全是前端从 accounts 算出来的。
func TestAppJSPoolSummary(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; pool summary test skipped")
	}
	script := `const fs = require('fs');
const vm = require('vm');
const assert = require('assert');
const src = fs.readFileSync(process.argv[2], 'utf8');
const start = src.indexOf('function accBucket('), end = src.indexOf('function renderAccounts(');
assert.ok(start >= 0 && end > start, 'accBucket / poolSummary not found');
const body = { innerHTML: '' };
const ctx = { Object, Array, Math, Date,
  $: id => (id === 'sumBody' ? body : null),
  setHTML: (el, html) => { el.innerHTML = html; } };
vm.createContext(ctx);
vm.runInContext(src.slice(start, end) + '\nthis.poolSummary = poolSummary; this.renderPoolSummary = renderPoolSummary;', ctx);

const now = Date.parse('2026-11-14T12:00:00Z');
const later = '2026-11-14T13:00:00Z', past = '2026-11-14T11:00:00Z', zero = '0001-01-01T00:00:00Z';
const accounts = [
  // 国内：可用 2（含没写 realm 的老号、熔断已过期的号）/ 保留积分 1 / 冷却 1 / 禁用 1
  { uid: 'c1', realm: 'cn', credits: 100, credits_total: 500, breaker_until: zero },
  { uid: 'c2', credits: 40, credits_total: 500, breaker_until: past, degrade_until: past },
  { uid: 'c3', realm: 'cn', credits: 5, credits_total: 500, reserve_blocked: true },
  { uid: 'c4', realm: 'cn', credits: 0, credits_total: 500, cool_remaining_sec: 30, reserve_blocked: true },
  { uid: 'c5', realm: 'cn', credits: 7, credits_total: 500, disabled: true, paused: true, cool_remaining_sec: 30 },
  // 国际：可用 1 / 冷却 2（熔断、连败降权）/ 疑似失效 1 / 暂停 1；企业不限量不进积分
  { uid: 'g1', realm: 'global', credits: 50, credits_total: 200 },
  { uid: 'g2', realm: 'global', credits: 10, credits_total: 200, breaker_until: later },
  { uid: 'g3', realm: 'global', credits: 10, credits_total: 200, degrade_until: later },
  { uid: 'g4', realm: 'global', credits: 10, credits_total: 200, session_dead_fails: 2 },
  { uid: 'g5', realm: 'global', credits: 10, credits_total: 200, paused: true, reserve_blocked: true },
  { uid: 'g6', realm: 'global', credits: 99999, credits_total: -1 },
];
const s = ctx.poolSummary(accounts, now);
const pick = r => [r.total, r.ok, r.reserve, r.cooling, r.suspect, r.paused, r.disabled, r.credits, r.creditsTotal];
assert.deepStrictEqual(pick(s.cn), [5, 2, 1, 1, 0, 0, 1, 152, 2500], 'cn ' + JSON.stringify(s.cn));
assert.deepStrictEqual(pick(s.global), [6, 2, 0, 2, 1, 1, 0, 90, 1000], 'global ' + JSON.stringify(s.global));
assert.deepStrictEqual(pick(s.all), [11, 4, 1, 3, 1, 1, 1, 242, 3500], 'all ' + JSON.stringify(s.all));
// 每个账号恰好进一列：各状态之和 = 账号数。
for (const r of [s.cn, s.global, s.all]) {
  assert.strictEqual(r.ok + r.reserve + r.cooling + r.suspect + r.paused + r.disabled, r.total);
}
// 空池不报错，三行全 0。
assert.deepStrictEqual(pick(ctx.poolSummary(undefined, now).all), [0, 0, 0, 0, 0, 0, 0, 0, 0]);

// 渲染：三行（国内版 / 国际版 / 合计），积分是「剩余 / 总额」。
const RealDate = Date;
ctx.Date = class extends RealDate { static now() { return now; } };
ctx.renderPoolSummary({ accounts });
const rows = body.innerHTML.split('</tr>').filter(Boolean);
assert.strictEqual(rows.length, 3, body.innerHTML);
assert.ok(rows[0].includes('国内版') && rows[0].includes('152 / 2500'), rows[0]);
assert.ok(rows[1].includes('国际版') && rows[1].includes('90 / 1000'), rows[1]);
assert.ok(rows[2].includes('合计') && rows[2].includes('242 / 3500') && rows[2].includes('class="all"'), rows[2]);
console.log('pool summary passed');`
	path := filepath.Join(t.TempDir(), "poolsum.cjs")
	if err := os.WriteFile(path, []byte(script), 0600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(node, path, "app.js").CombinedOutput(); err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
}

// 接线：概况表的容器在页面里，loadOverview 每轮都把响应交给 renderPoolSummary。
// 少了任何一头，表就永远是空的——渲染函数本身测不到这个缺口。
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
}
