package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/backup"
	"github.com/tokenetic-ai/ai-hub/internal/docs/rag"
	"github.com/tokenetic-ai/ai-hub/internal/store"
	"gopkg.in/yaml.v3"
)

// backupPaths are this AI Hub's files, as the flags and config place them.
func backupPaths(configPath string) backup.Paths {
	return backup.Paths{Config: configPath, ChatDB: chatDBFile(configPath)}
}

func backupOptions(docsIndex bool) backup.Options {
	return backup.Options{DocsIndex: docsIndex, Version: buildInfo.Version, Build: buildInfo,
		ChatSchema: store.ChatSchemaVersion, RAGSchema: rag.RagSchemaVersion}
}

// runBackupCLI is -backup FILE: a backup while AI Hub keeps running.
func runBackupCLI(configPath, dest string, out io.Writer) error {
	m, err := backup.WriteFile(context.Background(), dest, backupPaths(configPath), backupOptions(true))
	if err != nil {
		return fmt.Errorf("backup: %w", err)
	}
	var size int64
	if fi, err := os.Stat(dest); err == nil {
		size = fi.Size()
	}
	fmt.Fprintf(out, "Backed up %d files to %s (%s). It holds the passwords file and API keys: keep it somewhere safe.\n", len(m.Files), dest, mbText(size))
	fmt.Fprintf(out, "Not in it:\n  - %s\n", strings.Join(m.NotIncluded, "\n  - "))
	return nil
}

// runRestoreCLI is -restore FILE (or -restore-check FILE, a dry run).
func runRestoreCLI(configPath, archive string, dryRun bool, out io.Writer) error {
	p := backupPaths(configPath)
	if dryRun {
		m, err := backup.Check(archive, p, store.ChatSchemaVersion)
		if err != nil {
			return fmt.Errorf("restore check: %w", err)
		}
		fmt.Fprintf(out, "The backup is whole: %d files, made %s by AI Hub %s. Nothing was changed.\n",
			len(m.Files), m.Created.Local().Format("2 Jan 2006 15:04"), m.Version)
		return nil
	}
	if port, up := hubAnswering(configPath); up {
		return fmt.Errorf("restore: AI Hub is running (it answers on port %d). Stop it first (Linux: sudo systemctl stop ai-hub; macOS: launchctl bootout gui/$(id -u)/ai.tokenetic.ai-hub), restore, then start it again (Linux: sudo systemctl start ai-hub; macOS: bash install.sh)", port)
	}
	rep, err := backup.Restore(archive, p, store.ChatSchemaVersion)
	if err != nil {
		return fmt.Errorf("restore: %w", err)
	}
	fmt.Fprintf(out, "Restored %d files from the backup made %s by AI Hub %s.\n", len(rep.Restored),
		rep.Manifest.Created.Local().Format("2 Jan 2006 15:04"), rep.Manifest.Version)
	if len(rep.Aside) > 0 {
		fmt.Fprintf(out, "The files that were here are kept, renamed:\n  %s\n", strings.Join(rep.Aside, "\n  "))
	}
	fmt.Fprintf(out, "Start AI Hub again. Then check Settings → System (the programs) and the Models page: %s\n", strings.Join(rep.Manifest.NotIncluded, " "))
	return nil
}

// hubAnswering reports whether an AI Hub answers on this config's port (the
// one in the file, else 8080).
func hubAnswering(configPath string) (int, bool) {
	port := 8080
	// Only the port: a config this AI Hub can't fully load still names it.
	var c struct {
		ManagerPort int `yaml:"manager_port"`
	}
	if b, err := os.ReadFile(configPath); err == nil && yaml.Unmarshal(b, &c) == nil && c.ManagerPort > 0 {
		port = c.ManagerPort
	}
	hc := &http.Client{Timeout: 2 * time.Second}
	resp, err := hc.Get("http://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(port)) + "/health")
	if err != nil {
		var ne net.Error
		// Connection refused: nothing there. A timeout means something holds
		// the port: don't restore under it.
		return port, errors.As(err, &ne) && ne.Timeout()
	}
	resp.Body.Close()
	return port, true
}

func mbText(n int64) string {
	if n < 1<<20 {
		return fmt.Sprintf("%d KB", (n+1023)>>10)
	}
	return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
}
