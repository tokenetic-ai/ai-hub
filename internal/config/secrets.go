package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"
)

// Secrets are the values that ${NAME} in MCP servers' settings are read
// from, and SearXNG's secret (SEARXNG_SECRET), set by an admin in Settings. They live in secrets.json next to config.yaml (only its owner can
// read it), never in config.yaml, so exporting the config doesn't hand them
// out. The process environment still works as before and comes second.
type Secrets struct {
	mu   sync.RWMutex
	path string
	m    map[string]string
}

// SecretsFileName is the file next to config.yaml that holds the secrets.
const SecretsFileName = "secrets.json"

var secretNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)

const maxSecretLen = 8 << 10

// LoadSecrets reads secrets.json next to the config file; a missing file is
// no secrets yet.
func LoadSecrets(configPath string) (*Secrets, error) {
	s := &Secrets{path: filepath.Join(filepath.Dir(configPath), SecretsFileName), m: map[string]string{}}
	b, err := os.ReadFile(s.path)
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", s.path, err)
	}
	if err := json.Unmarshal(b, &s.m); err != nil {
		return nil, fmt.Errorf("reading %s: %w", s.path, err)
	}
	if s.m == nil {
		s.m = map[string]string{}
	}
	return s, nil
}

// Names lists the secrets that are set, sorted; never their values.
func (s *Secrets) Names() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]string, 0, len(s.m))
	for k := range s.m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Get is a secret's value, if it is set here (not the environment).
func (s *Secrets) Get(name string) (string, bool) { return s.get(name) }

func (s *Secrets) get(name string) (string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	v, ok := s.m[name]
	return v, ok
}

// Set stores a secret, or removes it when value is "", and writes the file.
func (s *Secrets) Set(name, value string) error {
	if !secretNameRe.MatchString(name) {
		return fmt.Errorf("invalid secret name %q: letters, digits and _, not starting with a digit (max 64)", name)
	}
	if len(value) > maxSecretLen || !utf8.ValidString(value) || strings.ContainsAny(value, "\r\n\x00") {
		return fmt.Errorf("the value of %s must be one line of text, at most %d KB", name, maxSecretLen>>10)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	next := make(map[string]string, len(s.m)+1)
	for k, v := range s.m {
		next[k] = v
	}
	if value == "" {
		delete(next, name)
	} else {
		next[name] = value
	}
	b, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return err
	}
	if err := writeSecretFile(s.path, b); err != nil {
		return err
	}
	s.m = next
	return nil
}

// writeSecretFile writes the secrets atomically and readable only by their
// owner, whatever an older file's mode was.
func writeSecretFile(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".secrets-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// activeSecrets is where LookupSecret looks first; nil (tests, tools) means
// only the environment.
var activeSecrets atomic.Pointer[Secrets]

// UseSecrets makes s the secrets LookupSecret reads, for the whole process.
func UseSecrets(s *Secrets) { activeSecrets.Store(s) }

// LookupSecret is a secret's value: from Settings (secrets.json) if set
// there, else from AI Hub's environment.
func LookupSecret(name string) (string, bool) {
	if s := activeSecrets.Load(); s != nil {
		if v, ok := s.get(name); ok {
			return v, true
		}
	}
	return os.LookupEnv(name)
}
