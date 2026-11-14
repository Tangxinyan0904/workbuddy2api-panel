package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/misakano7545/workbuddy2api-panel/internal/livecfg"
	"github.com/misakano7545/workbuddy2api-panel/internal/pool"
	"github.com/misakano7545/workbuddy2api-panel/internal/scheduler"
	"github.com/misakano7545/workbuddy2api-panel/internal/server"
	"github.com/misakano7545/workbuddy2api-panel/internal/upstream"
)

// 面板保存「封号潮暂停上限」（upstream.restriction_hold_seconds）后立刻作用到网关，
// 不进待重启清单；0 = 关闭暂停；负值被拒且不改动运行值。
func TestSaveConfigAppliesRestrictionHoldLive(t *testing.T) {
	cfg := Default()
	if err := cfg.normalize(); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(cfg)
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	live := livecfg.New(livecfg.Snapshot{})
	p := pool.New("")
	defer p.Close()
	up := upstream.New()
	sch := scheduler.New(scheduler.Config{Pool: p, Upstream: up})
	gw := server.NewHandler(server.Config{
		RestrictionHold: time.Duration(cfg.Upstream.RestrictionHoldSeconds) * time.Second,
	})
	if gw.RestrictionHold() != 30*time.Minute {
		t.Fatalf("启动值 = %v，want 缺省 30m", gw.RestrictionHold())
	}

	for _, tc := range []struct {
		body string
		want time.Duration
	}{
		{`{"upstream":{"restriction_hold_seconds":120}}`, 2 * time.Minute},
		{`{"upstream":{"restriction_hold_seconds":0}}`, 0},
		{`{"api_key":"other"}`, 0}, // 没提交这个字段：沿用上一次保存的值，不回落缺省
	} {
		fields, err := saveConfig([]byte(tc.body), path, live, p, up, sch, gw, nil, cfg)
		if err != nil {
			t.Fatalf("save %s: %v", tc.body, err)
		}
		if gw.RestrictionHold() != tc.want {
			t.Errorf("save %s: 网关生效值 = %v，want %v", tc.body, gw.RestrictionHold(), tc.want)
		}
		for _, f := range fields {
			if f == "upstream.restriction_hold_seconds" {
				t.Errorf("save %s: 热生效的字段不该进待重启清单 %v", tc.body, fields)
			}
		}
	}

	if _, err := saveConfig([]byte(`{"upstream":{"restriction_hold_seconds":-5}}`), path, live, p, up, sch, gw, nil, cfg); err == nil {
		t.Errorf("负值应被拒绝")
	}
	if gw.RestrictionHold() != 0 {
		t.Errorf("被拒的保存不得改动运行值，得到 %v", gw.RestrictionHold())
	}
}
