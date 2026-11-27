package config

import (
	"fmt"
	"slices"
	"strings"
)

const LoadModeDefault = "default"

// loadModes are the values Settings offers; llama.cpp's others (auto, mlock,
// mmap+mlock) can still go in extra_args as "-lm …".
var loadModes = []string{LoadModeDefault, "mmap", "none", "dio"}

func validLoadMode(m string) bool { return m == "" || slices.Contains(loadModes, m) }

func loadModeErr(field, m string) error {
	return fmt.Errorf("%s %q must be one of: %s", field, m, strings.Join(loadModes, ", "))
}

// removedLoadFlags were removed from llama-server in b10875 (#28334).
var removedLoadFlags = []string{"--no-mmap", "--mlock", "--mmap", "-dio", "--direct-io", "--no-direct-io"}

// RemovedFlag is the first removed flag in args, "" when none.
func RemovedFlag(args []string) string {
	for _, a := range args {
		for _, f := range removedLoadFlags {
			if a == f || strings.HasPrefix(a, f+"=") {
				return f
			}
		}
	}
	return ""
}

func removedFlagText(where, flag string) string {
	return fmt.Sprintf("%s: %s was removed in llama.cpp b10875 (Sept 2026); use load_mode", where, flag)
}

// CheckRemovedFlags refuses extra_args that a current llama-server rejects.
// Config files that already have them only warn (removedFlagWarnings), so a
// running server keeps starting after an upgrade.
func CheckRemovedFlags(where string, args []string) error {
	if f := RemovedFlag(args); f != "" {
		return fmt.Errorf("%s", removedFlagText(where, f))
	}
	return nil
}

// ImportRemovedFlags is what an import must not bring in: removed flags in
// the global or an instance's extra_args. The add-ons' own extra_args (which
// don't all run llama-server) only warn at boot.
func (cfg *Config) ImportRemovedFlags() error {
	if err := CheckRemovedFlags("extra_args", cfg.ExtraArgs); err != nil {
		return err
	}
	for _, ic := range cfg.Instances {
		if ic.ExtraArgs != nil {
			if err := CheckRemovedFlags("instance "+ic.Name+" extra_args", *ic.ExtraArgs); err != nil {
				return err
			}
		}
	}
	return nil
}

// RemovedFlagWarnings lists every removed flag in a loaded config, for the
// log at boot.
func (cfg *Config) RemovedFlagWarnings() []string {
	cfg.Mu.RLock()
	defer cfg.Mu.RUnlock()
	var out []string
	add := func(where string, args []string) {
		if f := RemovedFlag(args); f != "" {
			out = append(out, removedFlagText(where, f))
		}
	}
	add("extra_args", cfg.ExtraArgs)
	for _, ic := range cfg.ManagedInstancesLocked() {
		if ic.ExtraArgs != nil && LlamaServerConf(ic, cfg) {
			add("instance "+ic.Name+" extra_args", *ic.ExtraArgs)
		}
	}
	return out
}

// LlamaServerConf reports whether ic runs llama-server (not sd-server or
// audiocpp_server). cfg.mu must be held (read).
func LlamaServerConf(ic InstanceConf, cfg *Config) bool {
	switch ic.Role {
	case RoleImageGen:
		return false
	case RoleSpeech:
		e, ok := cfg.TextToSpeech.EntryFor(ic.Name)
		return ok && e.Preset.Engine != EngineAudioCpp
	}
	return true
}
