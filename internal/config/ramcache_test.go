package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRAMCacheConfig(t *testing.T) {
	if err := (RAMCacheConf{Enabled: true}).check(); err == nil {
		t.Error("enabled with no budget")
	}
	if err := (RAMCacheConf{BudgetGB: -1}).check(); err == nil {
		t.Error("negative budget")
	}
	cfg, err := decodeAndValidate("server_bin: /x\n")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RAMCache != (RAMCacheConf{ReserveGB: defaultRAMReserveGB}) {
		t.Errorf("defaults: %+v", cfg.RAMCache)
	}
	cfg.Path = filepath.Join(t.TempDir(), "config.yaml")
	on := RAMCacheConf{Enabled: true, BudgetGB: 96, ReserveGB: 24, Lock: true}
	if _, err := cfg.UpdateSettings(Settings{RAMCache: &on}, true); err != nil || cfg.RAMCache != on {
		t.Errorf("settings: %+v %v", cfg.RAMCache, err)
	}
	if s := cfg.GetSettings(); s.RAMCache == nil || *s.RAMCache != on {
		t.Errorf("get: %+v", s.RAMCache)
	}
	bad := RAMCacheConf{Enabled: true, BudgetGB: 0}
	if _, err := cfg.UpdateSettings(Settings{RAMCache: &bad}, true); err == nil || cfg.RAMCache != on {
		t.Errorf("a rejected update: %v %+v", err, cfg.RAMCache)
	}
	data, _ := os.ReadFile(cfg.Path)
	again, err := decodeAndValidate(string(data))
	if err != nil || again.RAMCache != on {
		t.Errorf("round trip: %+v %v\n%s", again, err, data)
	}
}
