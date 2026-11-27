package app

import (
	"net/http"
	"strings"
	"testing"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
)

// TestInstanceModelIsValidatedEverywhere is the P1 #16 regression: an
// instance's model went to `llama-server -hf <model>` without validateRepo or
// validateQuant, breaking the rule that every HF input is validated.
func TestInstanceModelIsValidatedEverywhere(t *testing.T) {
	const evil = "anything/at all:../x"

	if _, err := config.LoadConfig(writeConfig(t, validBase+"instances:\n  - name: a\n    model: \""+evil+"\"\n    port: 9001\n    gpu_ids: [0]\n")); err == nil {
		t.Error("loadConfig accepted an invalid HF model reference")
	}

	ws, _ := newTestServer(t)
	rr := doJSON(t, ws, http.MethodPost, "/api/config/instances", config.InstanceConf{Name: "a", Model: evil, Port: 9001, GPUIDs: []int{0}})
	if rr.Code != http.StatusBadRequest {
		t.Errorf("POST instance with invalid model: got %d, want 400", rr.Code)
	}

	rig := newFakeRig(t, "healthy", "a")
	rig.cfg.Instances[0].Model = evil
	inst := supervisor.NewInstance(rig.cfg.Instances[0], rig.cfg)
	if _, err := inst.Start(); err == nil || !strings.Contains(err.Error(), "owner/repo") {
		t.Errorf("Instance.Start with invalid model: err = %v, want a validation error before exec", err)
	}
	if inst.CurrentPid() != 0 {
		t.Error("a process was started for an invalid model reference")
	}
}
