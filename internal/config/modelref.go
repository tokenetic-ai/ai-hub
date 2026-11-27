package config

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// HuggingFace's own repo-id rules: each part starts and ends with [A-Za-z0-9_],
// may contain . _ - in between, and never contains ".." or "--". Quants are
// tags like Q4_K_M or UD-Q4_K_XL (no leading dash, so never a flag).
var (
	repoRe  = regexp.MustCompile(`^[A-Za-z0-9_](?:[A-Za-z0-9._-]{0,94}[A-Za-z0-9_])?/[A-Za-z0-9_](?:[A-Za-z0-9._-]{0,94}[A-Za-z0-9_])?$`)
	quantRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_-]{0,31}$`)
)

func ValidateRepo(repo string) error {
	if !repoRe.MatchString(repo) || strings.Contains(repo, "..") || strings.Contains(repo, "--") {
		return fmt.Errorf("invalid repo %q: must be owner/name using [A-Za-z0-9._-]", repo)
	}
	return nil
}

func ValidateQuant(quant string) error {
	if quant == "" {
		return nil
	}
	if !quantRe.MatchString(quant) {
		return fmt.Errorf("invalid quant %q: must be 1-32 of [A-Za-z0-9_-], not starting with -", quant)
	}
	return nil
}

// IsLocalModel reports whether an instance's model is a file path (passed to
// llama-server with -m) rather than a HuggingFace reference (passed with -hf).
func IsLocalModel(m string) bool {
	return strings.HasPrefix(m, "/") || strings.HasSuffix(m, ".gguf")
}

// ValidateModelRef checks an instance's model. HuggingFace references
// ("owner/repo" or "owner/repo:QUANT") go through validateRepo/validateQuant
// like every other HF input before they reach exec.Command.
func ValidateModelRef(m string) error {
	if IsLocalModel(m) {
		return nil
	}
	repo, quant, _ := strings.Cut(m, ":")
	if err := ValidateRepo(repo); err != nil {
		return fmt.Errorf("model must be a .gguf path or owner/repo[:QUANT]: %w", err)
	}
	if err := ValidateQuant(quant); err != nil {
		return fmt.Errorf("model must be a .gguf path or owner/repo[:QUANT]: %w", err)
	}
	return nil
}

// HuggingfaceHubDir resolves the HF hub cache with huggingface_hub's own
// precedence, so the manager and Python tooling share one cache. Paths are
// cleaned: delete compares prefixes and a trailing slash broke the match.
func HuggingfaceHubDir() string {
	for _, env := range []string{"HF_HUB_CACHE", "HUGGINGFACE_HUB_CACHE"} {
		if v := os.Getenv(env); v != "" {
			return filepath.Clean(v)
		}
	}
	if v := os.Getenv("HF_HOME"); v != "" {
		return filepath.Join(v, "hub")
	}
	if v := os.Getenv("XDG_CACHE_HOME"); v != "" {
		return filepath.Join(v, "huggingface", "hub")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".cache", "huggingface", "hub")
}
