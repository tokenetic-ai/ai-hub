package supervisor

import (
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/fakes"
)

// TestSettingsUpdateDuringSupervisionIsRaceFree is the P1 #7 regression: the
// restart loop and health loop read max_restarts, restart_delay,
// health_check_interval and unhealthy_after without cfg.mu while PUT
// /api/settings wrote them. Run under -race.
func TestSettingsUpdateDuringSupervisionIsRaceFree(t *testing.T) {
	rig := newFakeRig(t, "crash-after", "crashy", "steady")
	rig.cfg.RestartDelay = config.Duration{Duration: 5 * time.Millisecond}
	rig.cfg.HealthCheckInterval = config.Duration{Duration: 10 * time.Millisecond}
	rig.cfg.MaxRestarts = 0
	*rig.cfg.Instances[0].ExtraArgs = append(*rig.cfg.Instances[0].ExtraArgs, "--fake-crash-after", "20ms")
	*rig.cfg.Instances[1].ExtraArgs = []string{"--fake-mode", "healthy", "--fake-pid-dir", rig.pidDir}
	m := NewManager(rig.cfg)
	defer m.Shutdown()

	for _, n := range []string{"crashy", "steady"} {
		if err := m.StartInstance(n); err != nil {
			t.Fatal(err)
		}
	}
	fakes.WaitFor(t, 3*time.Second, "a few restarts", func() bool { return m.Get("crashy").RestartCount() >= 2 })

	deadline := time.Now().Add(400 * time.Millisecond)
	for i := 0; time.Now().Before(deadline); i++ {
		_, err := rig.cfg.UpdateSettings(config.Settings{
			RestartDelay:        []string{"5ms", "7ms"}[i%2],
			HealthCheckInterval: []string{"10ms", "12ms"}[i%2],
			MaxRestarts:         intp(i % 2),
			NGL:                 intp(1),
			ContextLength:       intp(128),
		}, true)
		if err != nil {
			t.Fatal(err)
		}
		rig.cfg.Mu.Lock()
		rig.cfg.UnhealthyAfter = i % 3
		rig.cfg.Mu.Unlock()
		time.Sleep(time.Millisecond)
	}
}
