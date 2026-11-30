package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/backup"
	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/httpx"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
)

// Settings → Backup: download a backup now (with the admin's password, as
// it holds everyone's password hashes, the secrets and the API keys), back
// up into the backup folder now, and the nightly backup there.

var (
	// backupTick is how often the schedule looks at the clock.
	backupTick = 10 * time.Minute
	// backupLinkTTL is how long a download link works (once).
	backupLinkTTL = 2 * time.Minute
)

// backupName is a backup the schedule (or Back up now) wrote; only these are
// pruned, so other files in the folder are safe.
var backupName = regexp.MustCompile(`^ai-hub-backup-(\d{8})-(\d{4})\.tar\.gz$`)

type backupState struct {
	mu      sync.Mutex
	links   map[string]time.Time // one-time download links, by token
	running bool
	last    *backupRun
}

// backupRun is the last backup into the folder, for Settings.
type backupRun struct {
	At        time.Time `json:"at"`
	File      string    `json:"file,omitempty"`
	Size      int64     `json:"size,omitempty"`
	Error     string    `json:"error,omitempty"`
	Scheduled bool      `json:"scheduled"`
}

type backupFile struct {
	Name string    `json:"name"`
	Size int64     `json:"size"`
	At   time.Time `json:"at"`
}

// backupPaths are this AI Hub's files: the chat database it has open, else
// where the flags put it.
func (ws *WebServer) backupPaths() backup.Paths {
	p := backupPaths(ws.Cfg.Path)
	if ws.Chats != nil && ws.Chats.Store != nil && ws.Chats.Store.Path != "" {
		p.ChatDB = ws.Chats.Store.Path
	}
	return p
}

// handleBackup is GET: the settings, the folder's backups, the last result
// and what to type to restore; POST {password}: a one-time download link.
func (ws *WebServer) handleBackup(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		b := ws.Cfg.GetBackup()
		dir := b.DirFor(ws.Cfg.Path)
		ws.backups.mu.Lock()
		last, running := ws.backups.last, ws.backups.running
		ws.backups.mu.Unlock()
		p := ws.backupPaths()
		httpx.WriteJSON(w, http.StatusOK, map[string]any{
			"settings":    b,
			"dir":         dir,
			"default_dir": config.BackupConf{}.DirFor(ws.Cfg.Path),
			"keep":        b.KeepOrDefault(),
			"time":        b.TimeOrDefault(),
			"docs_index":  b.WithDocsIndex(),
			"files":       listBackups(dir),
			"last":        last,
			"running":     running,
			"restore":     map[string]any{"config": p.Config, "chat_db": p.ChatDB, "chat_db_flag": chatDBPath != ""},
		})
	case http.MethodPost:
		var pw passwordField
		r.Body = http.MaxBytesReader(w, r.Body, httpx.MaxJSONBody)
		_ = json.NewDecoder(r.Body).Decode(&pw)
		if ws.users != nil {
			if pw.Password == "" {
				needPassword(w, "a backup holds everyone's passwords, the secrets and the API keys")
				return
			}
			if !ws.confirmPassword(w, r, pw.Password) {
				return
			}
		}
		if _, err := os.Stat(ws.backupPaths().ChatDB); err != nil {
			http.Error(w, "There is no chat database to back up yet.", http.StatusConflict)
			return
		}
		tok := make([]byte, 24)
		rand.Read(tok)
		t := hex.EncodeToString(tok)
		ws.backups.mu.Lock()
		if ws.backups.links == nil {
			ws.backups.links = map[string]time.Time{}
		}
		now := time.Now()
		for k, exp := range ws.backups.links {
			if now.After(exp) {
				delete(ws.backups.links, k)
			}
		}
		ws.backups.links[t] = now.Add(backupLinkTTL)
		ws.backups.mu.Unlock()
		httpx.WriteJSON(w, http.StatusOK, map[string]string{"url": "/api/backup/download?t=" + t})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// handleBackupDownload streams a backup for a link POST /api/backup made;
// each link works once, for two minutes.
func (ws *WebServer) handleBackupDownload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	t := r.URL.Query().Get("t")
	ws.backups.mu.Lock()
	exp, ok := ws.backups.links[t]
	delete(ws.backups.links, t)
	ws.backups.mu.Unlock()
	if t == "" || !ok || time.Now().After(exp) {
		http.Error(w, "This download link has expired. Press Download backup again.", http.StatusGone)
		return
	}
	host, _ := os.Hostname()
	host = strings.Trim(regexp.MustCompile(`[^A-Za-z0-9-]+`).ReplaceAllString(strings.Split(host, ".")[0], "-"), "-")
	name := "ai-hub-backup-" + cmpOr(host, "home") + "-" + time.Now().Format("20060102-1504") + ".tar.gz"
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", contentDisposition("attachment", name))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	m, err := backup.Create(r.Context(), w, ws.backupPaths(), backupOptions(ws.Cfg.GetBackup().WithDocsIndex()))
	if err != nil {
		// The answer has started: the browser sees a broken download, the
		// log says why.
		log.Printf("backup download failed: %v", err)
		return
	}
	ws.Mgr.Events.Add(supervisor.EvConfig, "", fmt.Sprintf("backup downloaded (%d files)", len(m.Files)))
}

// handleBackupNow writes a backup into the backup folder now.
func (ws *WebServer) handleBackupNow(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	run, ok := ws.backupToFolder(r.Context(), time.Now(), false)
	if !ok {
		http.Error(w, "A backup is already being made.", http.StatusConflict)
		return
	}
	if run.Error != "" {
		http.Error(w, run.Error, http.StatusInternalServerError)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, run)
}

// startBackupSchedule runs the nightly backup until ctx ends.
func (ws *WebServer) startBackupSchedule(ctx context.Context) {
	go func() {
		t := time.NewTicker(backupTick)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-t.C:
				ws.scheduledBackup(ctx, now)
			}
		}
	}()
}

// scheduledBackup backs up when the nightly backup is on, its time has come
// today and the folder has none from today yet (so a restart doesn't make
// another).
func (ws *WebServer) scheduledBackup(ctx context.Context, now time.Time) {
	b := ws.Cfg.GetBackup()
	if !b.Enabled {
		return
	}
	at, err := time.ParseInLocation("15:04", b.TimeOrDefault(), now.Location())
	if err != nil {
		return
	}
	due := time.Date(now.Year(), now.Month(), now.Day(), at.Hour(), at.Minute(), 0, 0, now.Location())
	if now.Before(due) {
		return
	}
	day := now.Format("20060102")
	for _, f := range listBackups(b.DirFor(ws.Cfg.Path)) {
		if strings.HasPrefix(f.Name, "ai-hub-backup-"+day+"-") {
			return
		}
	}
	ws.backupToFolder(ctx, now, true)
}

// backupToFolder writes a backup into the backup folder and prunes the old
// ones; false when another one is being made.
func (ws *WebServer) backupToFolder(ctx context.Context, now time.Time, scheduled bool) (backupRun, bool) {
	ws.backups.mu.Lock()
	if ws.backups.running {
		ws.backups.mu.Unlock()
		return backupRun{}, false
	}
	ws.backups.running = true
	ws.backups.mu.Unlock()
	defer func() {
		ws.backups.mu.Lock()
		ws.backups.running = false
		ws.backups.mu.Unlock()
	}()

	b := ws.Cfg.GetBackup()
	dir := b.DirFor(ws.Cfg.Path)
	run := backupRun{At: now, Scheduled: scheduled}
	err := os.MkdirAll(dir, 0o700)
	if err == nil {
		name := "ai-hub-backup-" + now.Format("20060102-1504") + ".tar.gz"
		dest := filepath.Join(dir, name)
		if _, serr := os.Stat(dest); serr == nil {
			// Two in one minute: don't overwrite the first.
			dest = filepath.Join(dir, "ai-hub-backup-"+now.Add(time.Minute).Format("20060102-1504")+".tar.gz")
		}
		if _, err = backup.WriteFile(ctx, dest, ws.backupPaths(), backupOptions(b.WithDocsIndex())); err == nil {
			run.File = filepath.Base(dest)
			if fi, serr := os.Stat(dest); serr == nil {
				run.Size = fi.Size()
			}
			err = pruneBackups(dir, b.KeepOrDefault())
		}
	}
	if err != nil {
		run.Error = err.Error()
		log.Printf("backup into %s failed: %v", dir, err)
		ws.Mgr.Events.Add(supervisor.EvError, "", "backup failed: "+err.Error())
	} else {
		log.Printf("backup saved: %s (%s)", filepath.Join(dir, run.File), mbText(run.Size))
		ws.Mgr.Events.Add(supervisor.EvConfig, "", fmt.Sprintf("backup saved: %s (%s)", run.File, mbText(run.Size)))
	}
	ws.backups.mu.Lock()
	ws.backups.last = &run
	ws.backups.mu.Unlock()
	return run, true
}

// listBackups are the backups in dir, newest first.
func listBackups(dir string) []backupFile {
	ents, err := os.ReadDir(dir)
	out := []backupFile{}
	if err != nil {
		return out
	}
	for _, e := range ents {
		if !e.Type().IsRegular() || !backupName.MatchString(e.Name()) {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		out = append(out, backupFile{Name: e.Name(), Size: fi.Size(), At: fi.ModTime()})
	}
	slices.SortFunc(out, func(a, b backupFile) int { return strings.Compare(b.Name, a.Name) })
	return out
}

// pruneBackups deletes all but the newest keep backups in dir (only files
// named like the ones AI Hub writes).
func pruneBackups(dir string, keep int) error {
	var errs []error
	for i, f := range listBackups(dir) {
		if i >= keep {
			if err := os.Remove(filepath.Join(dir, f.Name)); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
