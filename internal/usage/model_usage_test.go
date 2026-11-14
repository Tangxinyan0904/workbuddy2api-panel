package usage

import (
	"math"
	"testing"
	"time"
)

// 「模型用量」行按域分开：cn / global 的同名模型是两笔账，带域前缀的模型名与裸名并成一行。
// 一行里同时有用量、缓存命中率与积分；行序按合计 Token 降序。
func TestModelUsageSplitsByRealm(t *testing.T) {
	r := New("")
	now := time.Now()
	add := func(realm, model string, pt, ct, hit, miss int64, credit float64) {
		r.Add(now, realm, "u-"+realm, model, Delta{
			PromptTokens: pt, HasPromptTokens: true, CompletionTokens: ct, HasCompletion: true,
			CacheHitTokens: hit, CacheMissTokens: miss, HasCache: true,
			Credit: credit, HasCredit: true,
		}, true)
	}
	add("cn", "m1", 100, 20, 90, 10, 1.5)
	add("global", "m1", 300, 50, 150, 150, 4)
	add("global", "global:m1", 300, 50, 150, 150, 4) // 带域前缀：与上一条同一行
	add("global", "m2", 10, 5, 0, 10, 0)             // 限免：有积分样本，扣 0
	r.Add(now, "cn", "u-cn", "m3", Delta{}, false)     // 失败且没有任何用量 / 积分样本

	rows := r.SnapshotWindow(Window{}, nil, nil).ByRealmModel
	type key struct{ realm, model string }
	var got []key
	for _, x := range rows {
		got = append(got, key{x.Realm, x.Model})
	}
	want := []key{{"global", "m1"}, {"cn", "m1"}, {"global", "m2"}, {"cn", "m3"}}
	if len(got) != len(want) {
		t.Fatalf("rows = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("rows[%d] = %+v, want %+v（全部：%+v）", i, got[i], want[i], got)
		}
	}

	gm1 := rows[0]
	if gm1.Requests != 2 || gm1.PromptTokens != 600 || gm1.CompletionTok != 100 || gm1.TotalTokens != 700 {
		t.Errorf("global m1 用量 = %+v", gm1.Agg)
	}
	if gm1.CacheHitRate != 50 || gm1.Credits != 8 || gm1.CreditSamples != 2 {
		t.Errorf("global m1 缓存 / 积分 = 命中率 %v 积分 %v 样本 %d，want 50 / 8 / 2", gm1.CacheHitRate, gm1.Credits, gm1.CreditSamples)
	}
	if cm1 := rows[1]; cm1.CacheHitRate != 90 || cm1.Credits != 1.5 {
		t.Errorf("cn m1 缓存 / 积分 = %v / %v，want 90 / 1.5（不得混进 global 的量）", cm1.CacheHitRate, cm1.Credits)
	}
	if m3 := rows[3]; m3.Requests != 1 || m3.Errors != 1 || m3.CreditSamples != 0 || m3.CreditsPerHour != 0 {
		t.Errorf("只有失败请求的模型 = %+v，want 1 次请求 / 1 次失败 / 无积分样本", m3)
	}
}

// 「积分 / 小时」的分母是窗口实际覆盖的时长：窗口起点早于数据起点时从数据起点算，
// 窗口终点晚于此刻时算到此刻，不足 1 小时按 1 小时。
func TestWindowHours(t *testing.T) {
	now := time.Date(2026, 11, 14, 20, 0, 0, 0, time.Local)
	ago := func(h float64) time.Time { return now.Add(-time.Duration(h * float64(time.Hour))) }
	for _, tc := range []struct {
		name                string
		from, to, dataStart time.Time
		want                float64
	}{
		{"今天：零点到现在", ago(20), time.Time{}, ago(24 * 30), 20},
		{"昨天：整 24 小时，不随现在变", ago(44), ago(20), ago(24 * 30), 24},
		{"近 7 天但数据才 2 小时", ago(168), time.Time{}, ago(2), 2},
		{"全部历史：从数据起点算", time.Time{}, time.Time{}, ago(5), 5},
		{"终点在未来：算到现在", ago(3), now.Add(6 * time.Hour), ago(100), 3},
		{"零点刚过 10 分钟：按 1 小时", ago(1.0 / 6), time.Time{}, ago(100), 1},
		{"全部历史且没有数据", time.Time{}, time.Time{}, time.Time{}, 0},
		{"窗口整个在数据起点之前", ago(50), ago(40), ago(2), 0},
	} {
		if got := windowHours(tc.from, tc.to, tc.dataStart, now); math.Abs(got-tc.want) > 1e-9 {
			t.Errorf("%s: windowHours = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// 积分 / 小时 = 窗口内该模型的积分 ÷ 窗口时长；没有积分样本的行不伪造 0 速率之外的数。
func TestModelUsageCreditsPerHour(t *testing.T) {
	r := New("")
	t0 := time.Now().Truncate(time.Hour).Add(-10 * time.Hour)
	r.Add(t0.Add(-24*time.Hour), "global", "u", "old", Delta{Credit: 100, HasCredit: true}, true) // 数据起点，窗口外
	r.Add(t0.Add(time.Hour), "global", "u", "m1", Delta{Credit: 6, HasCredit: true}, true)
	r.Add(t0.Add(2*time.Hour), "global", "u", "m1", Delta{Credit: 2, HasCredit: true}, true)
	r.Add(t0.Add(2*time.Hour), "global", "u", "m2", Delta{PromptTokens: 9, HasPromptTokens: true}, true) // 没观测到积分

	s := r.SnapshotWindow(Window{From: t0, To: t0.Add(4 * time.Hour)}, nil, nil)
	if s.WindowHours != 4 {
		t.Fatalf("WindowHours = %v, want 4", s.WindowHours)
	}
	if len(s.ByRealmModel) != 2 {
		t.Fatalf("窗口外的模型不该出现: %+v", s.ByRealmModel)
	}
	for _, x := range s.ByRealmModel {
		switch x.Model {
		case "m1":
			if x.Credits != 8 || x.CreditsPerHour != 2 {
				t.Errorf("m1 积分 %v、每小时 %v，want 8 / 2", x.Credits, x.CreditsPerHour)
			}
		case "m2":
			if x.CreditSamples != 0 || x.CreditsPerHour != 0 {
				t.Errorf("m2 没有积分样本，每小时应为 0: %+v", x)
			}
		default:
			t.Errorf("意外的行 %+v", x)
		}
	}
}
