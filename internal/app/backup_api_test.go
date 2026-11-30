package app

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/backup"
	"github.com/tokenetic-ai/ai-hub/internal/store"
)

// rootPassword is withAdminAndUser's admin password.
const rootPassword = "root-password"

// TestBackupDownload: downloading a backup needs the admin's password and
// gives a link that works once; the archive is whole. Users can't.
func TestBackupDownload(t *testing.T) {
	rig := newUsersRig(t)
	admin, bob, _ := withAdminAndUser(t, rig)
	if code, out := admin.do("POST", "/api/backup", map[string]any{}); code != http.StatusPreconditionRequired || !strings.Contains(string(out), "passwords") {
		t.Fatalf("no password: %d %s", code, out)
	}
	if code, _ := admin.do("POST", "/api/backup", map[string]any{"password": "wrong-one"}); code != http.StatusForbidden {
		t.Fatalf("wrong password: %d", code)
	}
	code, out := admin.do("POST", "/api/backup", map[string]any{"password": rootPassword})
	if code != http.StatusOK {
		t.Fatalf("%d %s", code, out)
	}
	var link struct{ URL string }
	json.Unmarshal(out, &link)
	if !strings.HasPrefix(link.URL, "/api/backup/download?t=") {
		t.Fatalf("link %q", link.URL)
	}
	if code, _ := bob.do("GET", link.URL, nil); code != http.StatusForbidden {
		t.Errorf("a user used the admin's link: %d", code)
	}
	resp, body := admin.raw("GET", link.URL, nil)
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "application/gzip" || !strings.Contains(resp.Header.Get("Content-Disposition"), "ai-hub-backup-") {
		t.Fatalf("download: %d %v", resp.StatusCode, resp.Header)
	}
	m, err := backup.Unpack(bytes.NewReader(body), t.TempDir(), rig.ws.backupPaths())
	if err != nil {
		t.Fatalf("the download isn't a whole backup: %v", err)
	}
	if m.ChatSchema != store.ChatSchemaVersion {
		t.Errorf("manifest %+v", m)
	}
	if code, _ := admin.do("GET", link.URL, nil); code != http.StatusGone {
		t.Errorf("a link worked twice: %d", code)
	}
	for _, p := range []string{"/api/backup", "/api/backup/now"} {
		if code, _ := bob.do("POST", p, map[string]any{"password": "x"}); code != http.StatusForbidden {
			t.Errorf("a user may POST %s: %d", p, code)
		}
	}
	if code, _ := bob.do("GET", "/api/backup", nil); code != http.StatusForbidden {
		t.Errorf("a user sees the backups: %d", code)
	}
}

func TestBackupLinkExpires(t *testing.T) {
	old := backupLinkTTL
	backupLinkTTL = 20 * time.Millisecond
	defer func() { backupLinkTTL = old }()
	rig := newUsersRig(t)
	admin, _, _ := withAdminAndUser(t, rig)
	_, out := admin.do("POST", "/api/backup", map[string]any{"password": rootPassword})
	var link struct{ URL string }
	json.Unmarshal(out, &link)
	time.Sleep(50 * time.Millisecond)
	if code, out := admin.do("GET", link.URL, nil); code != http.StatusGone || !strings.Contains(string(out), "expired") {
		t.Errorf("an old link: %d %s", code, out)
	}
	if code, _ := admin.do("GET", "/api/backup/download?t=made-up", nil); code != http.StatusGone {
		t.Errorf("a made-up link: %d", code)
	}
}

// TestNightlyBackup: once a day after its time, into the folder, keeping
// the newest; other files there are left alone; a restart the same day
// doesn't make another.
func TestNightlyBackup(t *testing.T) {
	rig := newUsersRig(t)
	admin, _, _ := withAdminAndUser(t, rig)
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "my-notes.txt"), []byte("mine"), 0o600)
	// A new folder needs the password.
	set := map[string]any{"backup": map[string]any{"enabled": true, "dir": dir, "keep": 2, "time": "03:00"}}
	if code, out := admin.do("PUT", "/api/settings", set); code != http.StatusPreconditionRequired {
		t.Fatalf("a new folder without the password: %d %s", code, out)
	}
	set["password"] = rootPassword
	if code, out := admin.do("PUT", "/api/settings", set); code != http.StatusOK {
		t.Fatalf("%d %s", code, out)
	}
	ctx := context.Background()
	day := func(d, h int) time.Time { return time.Date(2026, 11, d, h, 30, 0, 0, time.Local) }
	rig.ws.scheduledBackup(ctx, day(1, 2)) // before 03:00
	if n := len(listBackups(dir)); n != 0 {
		t.Fatalf("%d backups before their time", n)
	}
	for _, d := range []int{1, 2, 3} {
		rig.ws.scheduledBackup(ctx, day(d, 4))
		rig.ws.scheduledBackup(ctx, day(d, 5)) // the same day again
	}
	got := listBackups(dir)
	if len(got) != 2 || got[0].Name != "ai-hub-backup-20261103-0430.tar.gz" || got[1].Name != "ai-hub-backup-20261102-0430.tar.gz" {
		t.Errorf("backups: %+v", got)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "my-notes.txt")); string(b) != "mine" {
		t.Error("another file in the folder was touched")
	}
	if fi, _ := os.Stat(filepath.Join(dir, got[0].Name)); fi.Mode().Perm() != 0o600 {
		t.Errorf("a backup is %v", fi.Mode().Perm())
	}
	var info struct {
		Last  *backupRun
		Files []backupFile
	}
	_, out := admin.do("GET", "/api/backup", nil)
	json.Unmarshal(out, &info)
	if info.Last == nil || !info.Last.Scheduled || info.Last.Error != "" || len(info.Files) != 2 {
		t.Errorf("GET /api/backup: %s", out)
	}
	// Turned off: nothing more.
	admin.do("PUT", "/api/settings", map[string]any{"backup": map[string]any{"enabled": false, "dir": dir, "keep": 2}})
	rig.ws.scheduledBackup(ctx, day(4, 4))
	if n := len(listBackups(dir)); n != 2 {
		t.Errorf("off, but %d backups", n)
	}
	// Back up now works while it's off.
	if code, out := admin.do("POST", "/api/backup/now", nil); code != http.StatusOK {
		t.Errorf("back up now: %d %s", code, out)
	}
}

// TestBackupScheduleStops: the schedule ends with AI Hub's API context.
func TestBackupScheduleStops(t *testing.T) {
	old := backupTick
	backupTick = 5 * time.Millisecond
	defer func() { backupTick = old }()
	rig := newUsersRig(t)
	dir := t.TempDir()
	rig.ws.Cfg.Mu.Lock()
	rig.ws.Cfg.Backup.Enabled, rig.ws.Cfg.Backup.Dir, rig.ws.Cfg.Backup.Time = true, dir, "00:00"
	rig.ws.Cfg.Mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	rig.ws.startBackupSchedule(ctx)
	deadline := time.Now().Add(3 * time.Second)
	for len(listBackups(dir)) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if len(listBackups(dir)) != 1 {
		t.Fatalf("backups: %+v", listBackups(dir))
	}
}
