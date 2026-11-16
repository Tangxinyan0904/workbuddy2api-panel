// poolsummary.go 账号池概况：按域（国内 / 国际）与全池数各状态的账号数与积分。
//
// 面板首页的「账号池概况」表（/panel/api/overview 的 pool_summary）与导入网关的
// GET /ops/pool 共用这一份统计——两处各算一遍，迟早出现「面板说 18 个可用、接口说
// 20 个」。
package panel

import (
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/pool"
)

// realmSummary 一个域（或全池）的账号数与积分。每个账号恰好计入一个状态，
// 所以 Available + Reserve + Cooling + Suspect + Paused + Disabled == Total。
type realmSummary struct {
	Total     int `json:"total"`
	Available int `json:"available"` // 可用：下面几种状态都不是
	Reserve   int `json:"reserve"`   // 保留积分停牌：余额到了保留线，不再接单
	Cooling   int `json:"cooling"`   // 冷却中：限流 / 积分冷却、熔断、连败降权
	Suspect   int `json:"suspect"`   // 疑似登录失效：会话判死计数已 >0，还没到禁用
	Paused    int `json:"paused"`    // 已暂停选号
	Disabled  int `json:"disabled"`  // 已禁用
	// Credits / CreditsTotal 未禁用账号的积分剩余与总额：禁用号的余额是封号前的冻结快照，
	// pool.Status 对它一律报 0（真实快照在 CreditsRaw），所以不进这里。AvailableCredits
	// 只算「可用」账号的剩余——冷却中的号余额再多此刻也用不上。企业版不限量（总额 -1）
	// 没有可相加的数，三项都不计它。
	Credits          int64 `json:"credits"`
	CreditsTotal     int64 `json:"credits_total"`
	AvailableCredits int64 `json:"available_credits"`
}

// poolSummary 国内 / 国际 / 全池三行。
type poolSummary struct {
	CN     realmSummary `json:"cn"`
	Global realmSummary `json:"global"`
	All    realmSummary `json:"all"`
}

// summarizePool 把账号状态列表汇总成概况。
//
// 每个账号归哪一列，与面板账号表那一行的状态标签同序（app.js renderAccounts）：
// 禁用 > 暂停 > 冷却 > 保留积分 > 疑似失效 > 可用。改行内标签的判定时这里要跟着改，
// 否则概况的数字和表里数出来的对不上。域的口径同账号表的分类标签：realm == "global"
// 是国际版，其余都算国内版。
func summarizePool(list []pool.Status, now time.Time) poolSummary {
	var s poolSummary
	for _, st := range list {
		rows := [2]*realmSummary{&s.CN, &s.All}
		if st.Realm == "global" {
			rows[0] = &s.Global
		}
		available := false
		for _, r := range rows {
			r.Total++
			switch {
			case st.Disabled:
				r.Disabled++
			case st.Paused:
				r.Paused++
			case st.Cooling || now.Before(st.DegradeUntil):
				r.Cooling++
			case st.ReserveBlocked:
				r.Reserve++
			case st.SessionDeadFails > 0:
				r.Suspect++
			default:
				r.Available++
				available = true
			}
			if st.CreditsTotal == -1 {
				continue
			}
			r.Credits += st.Credits
			r.CreditsTotal += max(0, st.CreditsTotal)
			if available {
				r.AvailableCredits += st.Credits
			}
		}
	}
	return s
}
