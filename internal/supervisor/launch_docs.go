package supervisor

import (
	"errors"
	"fmt"
	"strings"

	"github.com/tokenetic-ai/ai-hub/internal/config"
)

// keepLastArgs is args with only the last of each group of flags (and its
// value): the own args come last, so theirs stay.
func keepLastArgs(args []string, groups [][]string) []string {
	match := func(i int) (group, width int) {
		for g, names := range groups {
			for _, n := range names {
				if args[i] == n {
					return g, min(2, len(args)-i)
				}
				if strings.HasPrefix(args[i], n+"=") {
					return g, 1
				}
			}
		}
		return -1, 1
	}
	type hit struct{ g, i, w int }
	var hits []hit
	last := map[int]int{}
	for i := 0; i < len(args); {
		g, w := match(i)
		if g >= 0 {
			hits = append(hits, hit{g, i, w})
			last[g] = i
		}
		i += w
	}
	drop := map[int]bool{}
	for _, h := range hits {
		for k := 0; k < h.w && last[h.g] != h.i; k++ {
			drop[h.i+k] = true
		}
	}
	out := make([]string, 0, len(args))
	for i, a := range args {
		if !drop[i] {
			out = append(out, a)
		}
	}
	return out
}

func IsDocRole(role string) bool { return role == config.RoleDocEmbed || role == config.RoleDocRerank }

var errDocModelMissing = errors.New("its model file isn't downloaded yet; AI Hub fetches it when it starts or when you start the model")

// docModelLaunch is a Docs model's instance as llama-server runs it: the
// pinned file's path in the HF cache (a stat, nothing more: buildLaunch
// runs under inst.mu).
func docModelLaunch(conf config.InstanceConf, cfg *config.Config) (config.InstanceConf, error) {
	cfg.Mu.RLock()
	e, ok := cfg.Docs.Model(conf.Name)
	cfg.Mu.RUnlock()
	if !ok {
		return conf, fmt.Errorf("%s isn't a model in the docs section", conf.Name)
	}
	p, ok := e.Preset.File.LocalPath()
	if !ok {
		return conf, errDocModelMissing
	}
	conf.Model = p
	return conf, nil
}
