package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/fakes"
)

// fakeReleases is GitHub's releases/latest, counting the requests.
func fakeReleases(t *testing.T, tag, name string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var n atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		w.Write([]byte(`{"tag_name":"` + tag + `","name":"` + name + `","html_url":"https://github.com/tokenetic-ai/ai-hub/releases/tag/` + tag + `","published_at":"2026-11-28T10:00:00Z"}`))
	}))
	t.Cleanup(s.Close)
	return s, &n
}

// withVersion makes this test's build the given version.
func withVersion(t *testing.T, v string) {
	t.Helper()
	old := buildInfo.Version
	buildInfo.Version = v
	t.Cleanup(func() { buildInfo.Version = old })
}

func fastWatch(url string) *updateWatch {
	u := newUpdateWatch()
	u.url, u.first, u.every = url, 10*time.Millisecond, 30*time.Millisecond
	return u
}

// TestUpdateCheckShowsNewRelease: a release build asks GitHub soon after
// start and shows admins the newer release (red for a security fix); users
// never see it.
func TestUpdateCheckShowsNewRelease(t *testing.T) {
	withVersion(t, "v0.2.0")
	gh, _ := fakeReleases(t, "v0.3.1", "v0.3.1 (security fix)")
	rig := newUsersRig(t)
	admin, bob, _ := withAdminAndUser(t, rig)
	rig.ws.updates = fastWatch(gh.URL)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rig.ws.startUpdateCheck(ctx)

	var st ServerStatus
	fakes.WaitFor(t, 3*time.Second, "the newer release in the status", func() bool {
		_, out := admin.do("GET", "/api/status", nil)
		st = ServerStatus{}
		json.Unmarshal(out, &st)
		return st.Update != nil && st.Update.Newer != nil
	})
	n := st.Update.Newer
	if n.Version != "v0.3.1" || !n.Security || !strings.HasPrefix(n.URL, "https://github.com/tokenetic-ai/ai-hub/releases/") {
		t.Errorf("newer = %+v", n)
	}
	if !st.Update.Release || !st.Update.On || st.Update.Checked.IsZero() {
		t.Errorf("update = %+v", st.Update)
	}
	_, out := bob.do("GET", "/api/status", nil)
	if strings.Contains(string(out), `"update"`) {
		t.Errorf("a user sees the update check: %s", out)
	}
}

// TestUpdateCheckSwitch: the setting is on by default; turning it off in
// Settings applies at once (no restart): no more requests, and the bar goes.
// It is saved in config.yaml.
func TestUpdateCheckSwitch(t *testing.T) {
	withVersion(t, "v0.2.0")
	gh, n := fakeReleases(t, "v0.3.0", "v0.3.0")
	rig := newUsersRig(t)
	admin, _, _ := withAdminAndUser(t, rig)
	rig.ws.updates = fastWatch(gh.URL)
	rig.ws.bootSections = rig.ws.Cfg.SectionsSig() // as run does once started

	var s struct {
		Updates *struct {
			Check *bool `json:"check"`
		} `json:"updates"`
	}
	_, out := admin.do("GET", "/api/settings", nil)
	json.Unmarshal(out, &s)
	if s.Updates == nil || s.Updates.Check != nil || !rig.ws.Cfg.UpdateCheckOn() {
		t.Fatalf("default: %s", out)
	}
	if code, out := admin.do("PUT", "/api/settings", map[string]any{"updates": map[string]any{"check": false}}); code != 200 {
		t.Fatalf("turning it off: %d %s", code, out)
	}
	if rig.ws.Cfg.UpdateCheckOn() {
		t.Fatal("still on")
	}
	if b, _ := os.ReadFile(rig.ws.Cfg.Path); !strings.Contains(string(b), "updates:\n    check: false") && !strings.Contains(string(b), "updates:\n  check: false") {
		t.Errorf("config.yaml lacks the setting:\n%s", b)
	}
	var st ServerStatus
	_, out = admin.do("GET", "/api/status", nil)
	json.Unmarshal(out, &st)
	if st.RestartNeeded {
		t.Error("the switch applies at once; it must not ask for a restart")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rig.ws.startUpdateCheck(ctx)
	time.Sleep(150 * time.Millisecond)
	if got := n.Load(); got != 0 {
		t.Errorf("%d requests while the check is off", got)
	}
	admin.do("PUT", "/api/settings", map[string]any{"updates": map[string]any{"check": true}})
	fakes.WaitFor(t, 3*time.Second, "a request once it's back on", func() bool { return n.Load() > 0 })
	fakes.WaitFor(t, 3*time.Second, "the newer release", func() bool { st := rig.ws.updateStatus(); return st.Newer != nil })
	admin.do("PUT", "/api/settings", map[string]any{"updates": map[string]any{"check": false}})
	if st := rig.ws.updateStatus(); st.Newer != nil || st.On {
		t.Errorf("turned off, the bar must go: %+v", st)
	}
}

// TestUpdateCheckNotForDevBuilds: a development build has nothing to compare,
// so it never asks.
func TestUpdateCheckNotForDevBuilds(t *testing.T) {
	for _, v := range []string{"dev", "v0.0.0-20261125120000-0123456789ab"} {
		withVersion(t, v)
		gh, n := fakeReleases(t, "v9.0.0", "v9.0.0")
		rig := newUsersRig(t)
		rig.ws.updates = fastWatch(gh.URL)
		ctx, cancel := context.WithCancel(context.Background())
		rig.ws.startUpdateCheck(ctx)
		time.Sleep(120 * time.Millisecond)
		cancel()
		if got := n.Load(); got != 0 {
			t.Errorf("%s: %d requests from a development build", v, got)
		}
		if st := rig.ws.updateStatus(); st.Release {
			t.Errorf("%s counted as a release", v)
		}
	}
}

// TestUpdateCheckStops: the loop ends with the API context.
func TestUpdateCheckStops(t *testing.T) {
	withVersion(t, "v0.2.0")
	gh, n := fakeReleases(t, "v0.3.0", "v0.3.0")
	rig := newUsersRig(t)
	rig.ws.updates = fastWatch(gh.URL)
	ctx, cancel := context.WithCancel(context.Background())
	rig.ws.startUpdateCheck(ctx)
	fakes.WaitFor(t, 3*time.Second, "a first request", func() bool { return n.Load() > 0 })
	cancel()
	time.Sleep(50 * time.Millisecond)
	after := n.Load()
	time.Sleep(150 * time.Millisecond)
	if n.Load() != after {
		t.Error("still asking after AI Hub stopped")
	}
}
