package supervisor

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"

	"github.com/tokenetic-ai/ai-hub/internal/config"
)

// llama.cpp's load mode (-lm/--load-mode, b10105+): how llama-server reads
// the model file. The flags it replaced (--no-mmap, --mlock, --mmap,
// --direct-io) were removed in b10875 and now fail as unknown arguments.
// load_mode is the global choice (Settings → Server defaults), an
// instance's load_mode overrides it; "default" (or unset) passes no flag, so
// llama-server uses its own default (mmap) as before.

const (
	// minLoadModeBuild is the first llama.cpp build with -lm.
	minLoadModeBuild = 10105
)

// effectiveLoadMode is the -lm value for an instance, "" for none.
func effectiveLoadMode(instMode, global string) string {
	m := instMode
	if m == "" {
		m = global
	}
	if m == config.LoadModeDefault {
		return ""
	}
	return m
}

// hasLoadModeArg reports whether args already pick a load mode.
func hasLoadModeArg(args []string) bool {
	return slices.ContainsFunc(args, func(a string) bool {
		return a == "-lm" || a == "--load-mode" || strings.HasPrefix(a, "--load-mode=")
	})
}

// InstanceWarnings is what an instance's row warns about its launch: a
// removed flag in the arguments it starts with, a load mode its build can't
// take.
func InstanceWarnings(inst *Instance) []string {
	var out []string
	cfg := inst.Cfg
	cfg.Mu.RLock()
	isLlama := config.LlamaServerConf(inst.Conf, cfg)
	args := cfg.ExtraArgs
	fix := "remove it from Settings > Server defaults > Extra llama-server arguments"
	if inst.Conf.ExtraArgs != nil {
		args, fix = *inst.Conf.ExtraArgs, "remove it from this instance's extra_args in config.yaml"
	}
	if f := config.RemovedFlag(args); f != "" && isLlama {
		out = append(out, fmt.Sprintf("Its arguments include %s, which llama.cpp removed in b10875 (Sept 2026), so a current llama-server won't start: %s and pick a load mode instead", f, fix))
	}
	cfg.Mu.RUnlock()
	if w := inst.launchWarning(); w != "" {
		out = append(out, w)
	}
	return out
}

// ---- llama-server's build number, read once per binary ----

var builds = struct {
	sync.Mutex
	m map[string]int
}{m: map[string]int{}}

func buildKey(bin string) string {
	if fi, err := os.Stat(bin); err == nil {
		return fmt.Sprintf("%s\x00%d\x00%d", bin, fi.Size(), fi.ModTime().UnixNano())
	}
	return bin
}

// cachedBuild is bin's build number if it was read before (0: it doesn't
// say); ok false when it wasn't read yet or the file changed since.
func cachedBuild(bin string) (int, bool) {
	k := buildKey(bin)
	builds.Lock()
	defer builds.Unlock()
	b, ok := builds.m[k]
	return b, ok
}

// readBuild is bin's build number from `bin --version`, run once per binary
// file; 0 when it doesn't say (a build without git, or not llama-server).
func readBuild(ctx context.Context, bin string) int {
	if b, ok := cachedBuild(bin); ok {
		return b
	}
	ctx, cancel := context.WithTimeout(ctx, versionTimeout)
	defer cancel()
	out, _ := exec.CommandContext(ctx, bin, "--version").CombinedOutput()
	b := parseBuild(string(out))
	builds.Lock()
	builds.m[buildKey(bin)] = b
	builds.Unlock()
	return b
}

// primeBuild reads server_bin's build before an instance that needs it to
// pick its load mode starts (buildLaunch runs under the instance's lock and
// only looks at the cache).
func (m *Manager) primeBuild(conf config.InstanceConf) {
	m.Cfg.Mu.RLock()
	bin, global := m.Cfg.ServerBin, m.Cfg.LoadMode
	isLlama := config.LlamaServerConf(conf, m.Cfg)
	m.Cfg.Mu.RUnlock()
	if !isLlama || effectiveLoadMode(conf.LoadMode, global) == "" {
		return
	}
	readBuild(context.Background(), bin)
}
