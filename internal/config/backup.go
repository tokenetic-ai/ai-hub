package config

import (
	"fmt"
	"path/filepath"
	"regexp"
)

// BackupConf is Settings → Backup's nightly backup: once a day, after Time,
// AI Hub writes a backup (accounts, chats, settings, secrets, Docs) into Dir
// and keeps the newest Keep. Off until the admin turns it on. A backup holds
// the passwords file and API keys, so a new folder asks for the admin's
// password. It applies at once: the schedule reads it every time.
type BackupConf struct {
	Enabled bool `yaml:"enabled" json:"enabled"`
	// Dir is the folder; empty means "backups" next to config.yaml.
	Dir string `yaml:"dir,omitempty" json:"dir"`
	// Keep is how many backups stay; older ones are deleted. 0 means 7.
	Keep int `yaml:"keep,omitempty" json:"keep"`
	// Time is when, each day, as HH:MM in this machine's time; empty means
	// 03:00.
	Time string `yaml:"time,omitempty" json:"time"`
	// DocsIndex adds the Docs search index (rag.db), so a restore needn't
	// rebuild it. Unset means yes.
	DocsIndex *bool `yaml:"docs_index,omitempty" json:"docs_index,omitempty"`
}

const (
	DefaultBackupKeep = 7
	DefaultBackupTime = "03:00"
	maxBackupKeep     = 365
)

var backupTimeRE = regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9]$`)

// KeepOrDefault is how many backups stay.
func (b BackupConf) KeepOrDefault() int {
	if b.Keep <= 0 {
		return DefaultBackupKeep
	}
	return b.Keep
}

// TimeOrDefault is when the nightly backup runs.
func (b BackupConf) TimeOrDefault() string {
	if b.Time == "" {
		return DefaultBackupTime
	}
	return b.Time
}

// WithDocsIndex reports whether backups include rag.db.
func (b BackupConf) WithDocsIndex() bool { return b.DocsIndex == nil || *b.DocsIndex }

// DirFor is the backup folder for the config at configPath.
func (b BackupConf) DirFor(configPath string) string {
	if b.Dir == "" {
		return filepath.Join(filepath.Dir(configPath), "backups")
	}
	return b.Dir
}

func (b BackupConf) check() error {
	if b.Dir != "" && !filepath.IsAbs(b.Dir) {
		return fmt.Errorf("backup.dir %q must be a full path, such as /srv/ai-hub-backups", b.Dir)
	}
	if b.Keep < 0 || b.Keep > maxBackupKeep {
		return fmt.Errorf("backup.keep must be 1-%d", maxBackupKeep)
	}
	if b.Time != "" && !backupTimeRE.MatchString(b.Time) {
		return fmt.Errorf("backup.time %q must be HH:MM, such as 03:00", b.Time)
	}
	return nil
}

// backupDirChange is why a new backup folder needs the admin's password.
func backupDirChange(old, c BackupConf) string {
	if filepath.Clean(old.Dir) == filepath.Clean(c.Dir) {
		return ""
	}
	return "backups (with everyone's passwords and the API keys) would be written to another folder"
}

// GetBackup is the nightly backup's settings.
func (cfg *Config) GetBackup() BackupConf {
	cfg.Mu.RLock()
	defer cfg.Mu.RUnlock()
	return cfg.Backup
}
