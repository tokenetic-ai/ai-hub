package app

import (
	"context"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/updates"
)

// updateWatch is the daily look for a newer AI Hub (Settings → About, "Tell
// me when a new version is out"). Admins see a bar when one is out, red for
// a security fix. It runs only in a release build (a development build has
// no version to compare) and only while the setting is on, which it reads
// before every request, so turning it off stops the next one at once.
type updateWatch struct {
	url          string
	client       *http.Client
	first, every time.Duration

	mu      sync.Mutex
	newer   *updates.Release
	checked time.Time
	err     string
}

// updatesURL and updatesFirst are where and when the first check goes;
// only the test binary's UI rig changes them.
var (
	updatesURL = updates.LatestURL
	// A little after start, so a restart loop doesn't hammer GitHub and the
	// check never slows the boot.
	updatesFirst = 2 * time.Minute
)

func newUpdateWatch() *updateWatch {
	return &updateWatch{
		url:    updatesURL,
		client: &http.Client{Timeout: 10 * time.Second},
		first:  updatesFirst,
		every:  24 * time.Hour,
	}
}

// UpdateStatus is what Settings → About and the admins' bar show.
type UpdateStatus struct {
	// Release: this is a release build, so it can be compared.
	Release bool `json:"release"`
	// On is the setting.
	On bool `json:"on"`
	// Checked is the last answer from GitHub; Error the last failure.
	Checked time.Time `json:"checked,omitempty"`
	Error   string    `json:"error,omitempty"`
	// Newer is the release that is newer than this one, if any.
	Newer *updates.Release `json:"newer,omitempty"`
}

// startUpdateCheck runs the check until ctx ends. A development build never
// asks.
func (ws *WebServer) startUpdateCheck(ctx context.Context) {
	u, current := ws.updates, buildInfo.Version
	if u == nil || !updates.IsRelease(current) {
		return
	}
	go func() {
		t := time.NewTimer(u.first)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			if ws.Cfg.UpdateCheckOn() {
				u.check(ctx, current)
			}
			t.Reset(u.every)
		}
	}()
}

func (u *updateWatch) check(ctx context.Context, current string) {
	rel, newer, err := updates.Check(ctx, u.client, u.url, current)
	u.mu.Lock()
	defer u.mu.Unlock()
	if err != nil {
		if ctx.Err() == nil {
			u.err = err.Error()
			log.Printf("update check: %v", err)
		}
		return
	}
	u.checked, u.err, u.newer = time.Now(), "", nil
	if newer {
		u.newer = &rel
		log.Printf("update check: AI Hub %s is out (this is %s)", rel.Version, current)
	}
}

// updateStatus is the admins' view of the check; nil without a watch.
func (ws *WebServer) updateStatus() *UpdateStatus {
	u := ws.updates
	if u == nil {
		return nil
	}
	st := &UpdateStatus{Release: updates.IsRelease(buildInfo.Version), On: ws.Cfg.UpdateCheckOn()}
	u.mu.Lock()
	defer u.mu.Unlock()
	st.Checked, st.Error = u.checked, u.err
	// Turned off: stop showing what an earlier check found.
	if st.On && u.newer != nil {
		r := *u.newer
		st.Newer = &r
	}
	return st
}
