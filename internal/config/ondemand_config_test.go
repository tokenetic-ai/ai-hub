package config

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

func TestOnDemandConfigRoundTrip(t *testing.T) {
	const in = `server_bin: /x
on_demand:
  enabled: true
  idle_unload: 5m
  load_timeout: 2m
  keep_min: 0s
  max_waiting: 8
instances:
  - name: big
    model: /m.gguf
    port: 9001
    gpu_ids: [2]
    load: on_demand
    idle_unload: 2h
  - name: never
    model: /m.gguf
    port: 9002
    gpu_ids: [2]
    load: on_demand
    idle_unload: 0s
`
	cfg, err := DecodeConfig([]byte(in))
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	// A file without phase 6's keys gets their defaults.
	want := OnDemandConf{Enabled: true, IdleUnload: Duration{5 * time.Minute}, LoadTimeout: Duration{2 * time.Minute}, MaxWaiting: 8,
		WarmEvictAfter: Duration{defaultWarmEvictAfter}, BatchWindow: Duration{defaultBatchWindow}, PreloadAfter: Duration{defaultPreloadAfter}}
	if cfg.OnDemand != want {
		t.Errorf("on_demand = %+v, want %+v", cfg.OnDemand, want)
	}
	big, never := cfg.Instances[0], cfg.Instances[1]
	if big.Load != LoadOnDemand || big.IdleUnload == nil || big.IdleUnload.Duration != 2*time.Hour {
		t.Errorf("big: %+v", big)
	}
	if never.IdleUnload == nil || never.IdleUnload.Duration != 0 {
		t.Errorf("idle_unload: 0s must stay 0 (never), not unset: %+v", never.IdleUnload)
	}
	p := cfg.OnDemandParams()
	if p.IdleUnloadFor(big) != 2*time.Hour || p.IdleUnloadFor(never) != 0 || p.IdleUnloadFor(InstanceConf{}) != 5*time.Minute {
		t.Error("idle_unload override")
	}

	out, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	again, err := DecodeConfig(out)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if again.OnDemand != cfg.OnDemand || !reflect.DeepEqual(again.Instances, cfg.Instances) {
		t.Errorf("round trip changed it:\n%s", out)
	}
}

func TestOldConfigsKeepTheirLoading(t *testing.T) {
	cfg, err := DecodeConfig([]byte("server_bin: /x\ninstances:\n  - {name: a, model: /m.gguf, port: 9001, gpu_ids: [0], auto_start: true}\n  - {name: b, model: /m.gguf, port: 9002, gpu_ids: [0]}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	if cfg.OnDemand != DefaultOnDemand() || cfg.OnDemand.Enabled {
		t.Errorf("a config without on_demand: %+v", cfg.OnDemand)
	}
	a, b := cfg.Instances[0], cfg.Instances[1]
	if a.LoadModeOrDefault() != LoadAlways || !a.BootStart() || b.LoadModeOrDefault() != LoadManual || b.BootStart() {
		t.Errorf("auto_start mapping: a=%s/%v b=%s/%v", a.LoadModeOrDefault(), a.BootStart(), b.LoadModeOrDefault(), b.BootStart())
	}
	// load decides when both are there.
	c := InstanceConf{AutoStart: true, Load: LoadOnDemand}
	if c.LoadModeOrDefault() != LoadOnDemand || c.BootStart() {
		t.Error("load must win over auto_start")
	}
	c.SyncLoad()
	if c.AutoStart {
		t.Error("syncLoad must clear auto_start for on_demand")
	}
	// Service models are always on; image models start themselves.
	if r := (ImageRecConf{}).InstanceConf(); r.LoadModeOrDefault() != LoadAlways || !r.BootStart() {
		t.Error("the image reader is always on")
	}
	img := InstanceConf{Role: RoleImageGen}
	if img.LoadModeOrDefault() != LoadAlways || img.BootStart() {
		t.Error("image models are always on, started by their own Boot")
	}
	// Phase 6: image_generation's load: on_demand loads one on request.
	img.Load = LoadOnDemand
	if img.LoadModeOrDefault() != LoadOnDemand || img.BootStart() {
		t.Error("an on-request image model")
	}
	for _, role := range []string{RoleReader, RoleSpeech, RolePromptEnhancer} {
		if ic := (InstanceConf{Role: role, Load: LoadOnDemand}); ic.LoadModeOrDefault() != LoadAlways {
			t.Errorf("%s must stay always on", role)
		}
	}
}

func TestOnDemandValidation(t *testing.T) {
	for _, tc := range []struct{ yaml, want string }{
		{"on_demand: {idle_unload: -1m}", "idle_unload"},
		{"on_demand: {keep_min: -1s}", "keep_min"},
		{"on_demand: {load_timeout: 5s}", "load_timeout"},
		{"on_demand: {load_timeout: 2h}", "load_timeout"},
		{"on_demand: {max_waiting: 10001}", "max_waiting"},
		{"on_demand: {max_waiting: -1}", "max_waiting"},
		{"instances: [{name: a, model: /m.gguf, port: 9001, gpu_ids: [0], load: sometimes}]", "load"},
		{"instances: [{name: a, model: /m.gguf, port: 9001, gpu_ids: [0], idle_unload: -5m}]", "idle_unload"},
	} {
		cfg, err := DecodeConfig([]byte("server_bin: /x\n" + tc.yaml + "\n"))
		if err == nil {
			err = cfg.Validate()
		}
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", tc.yaml, err)
		}
	}
	// The bounds themselves are fine.
	cfg, _ := DecodeConfig([]byte("server_bin: /x\non_demand: {load_timeout: 10s, max_waiting: 1, idle_unload: 0s, keep_min: 0s}\n"))
	if err := cfg.Validate(); err != nil {
		t.Error(err)
	}
	cfg, _ = DecodeConfig([]byte("server_bin: /x\non_demand: {load_timeout: 1h, max_waiting: 10000}\n"))
	if err := cfg.Validate(); err != nil {
		t.Error(err)
	}
}
