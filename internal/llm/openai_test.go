package llm

import (
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
)

func TestUpstreamTimeout(t *testing.T) {
	cfg := &config.Config{ExtraArgs: []string{"--timeout", "1800"}}
	for _, c := range []struct {
		extra *[]string
		want  time.Duration
	}{
		{nil, 30 * time.Minute}, // the global extra_args
		{&[]string{"-to", "3600"}, time.Hour},
		{&[]string{"--timeout=900"}, 15 * time.Minute},
		{&[]string{"--timeout", "60"}, supervisor.ChatTimeout}, // never below the default
		{&[]string{"-np", "2"}, supervisor.ChatTimeout},
	} {
		inst := supervisor.NewInstance(config.InstanceConf{Name: "x", ExtraArgs: c.extra}, cfg)
		if got := inst.UpstreamTimeout(); got != c.want {
			t.Errorf("%v: %s, want %s", c.extra, got, c.want)
		}
	}
	if ClientWithTimeout(supervisor.ChatTimeout) != ChatClient || ClientWithTimeout(time.Hour) != ClientWithTimeout(time.Hour) || ClientWithTimeout(time.Hour) == ChatClient {
		t.Error("clients are reused per timeout")
	}
}
