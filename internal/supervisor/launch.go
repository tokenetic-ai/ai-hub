package supervisor

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/tokenetic-ai/ai-hub/internal/config"
)

// launchSpec is everything needed to exec one llama-server run.
type launchSpec struct {
	bin  string
	Args []string
	Env  []string // added to the manager's own environment
	host string   // the --host value
	// warnings: what the launch couldn't do as configured.
	warnings []string
}

// BuildLaunch turns an instance and the current global settings into a
// command line. Per-instance overrides win over globals; extra_args go last so
// operators can override any manager default.
func BuildLaunch(conf config.InstanceConf, cfg *config.Config) (launchSpec, error) {
	if conf.Role == config.RoleImageGen {
		return buildImageGenLaunch(conf, cfg)
	}
	if conf.Role == config.RoleSpeech {
		if spec, ok, err := buildSpeechLaunch(conf, cfg); ok {
			return spec, err
		}
	}
	docModel := IsDocRole(conf.Role)
	if docModel {
		var err error
		if conf, err = docModelLaunch(conf, cfg); err != nil {
			return launchSpec{}, err
		}
	}
	cfg.Mu.RLock()
	spec := launchSpec{bin: cfg.ServerBin, host: cfg.Host}
	if docModel {
		// Only the manager talks to the Docs models.
		spec.host = "127.0.0.1"
	}
	ngl, mainGPU, ctxLen := cfg.NGL, cfg.MainGPU, cfg.ContextLength
	loadMode := effectiveLoadMode(conf.LoadMode, cfg.LoadMode)
	cacheK, cacheV, jinja := cfg.CacheTypeK, cfg.CacheTypeV, cfg.Jinja
	extraArgs := append([]string(nil), cfg.ExtraArgs...)
	gpuEnv := cfg.GPUEnvVar()
	cfg.Mu.RUnlock()

	if conf.Jinja != nil {
		jinja = *conf.Jinja
	}
	if conf.ExtraArgs != nil {
		extraArgs = *conf.ExtraArgs
	}
	if conf.NGL != nil {
		ngl = *conf.NGL
	}
	if conf.ContextLength != nil {
		ctxLen = *conf.ContextLength
	}
	if conf.CacheTypeK != nil {
		cacheK = *conf.CacheTypeK
	}
	if conf.CacheTypeV != nil {
		cacheV = *conf.CacheTypeV
	}

	args := []string{}
	if config.IsLocalModel(conf.Model) {
		args = append(args, "-m", conf.Model)
	} else {
		if err := config.ValidateModelRef(conf.Model); err != nil {
			return launchSpec{}, err
		}
		args = append(args, "-hf", conf.Model)
	}
	args = append(args,
		"--port", strconv.Itoa(conf.Port),
		"--host", spec.host,
		"-ngl", strconv.Itoa(ngl),
		"-c", strconv.Itoa(ctxLen),
	)

	if gpuEnv != "" {
		// The visibility variable renumbers the instance's GPUs from 0, so
		// main_gpu indexes into gpu_ids. With a single GPU only device 0 exists.
		if n := len(conf.GPUIDs); n > 1 {
			mg := mainGPU
			if mg >= n {
				mg = 0
			}
			ratio := fmt.Sprintf("%.2f", 1.0/float64(n))
			parts := make([]string, n)
			for i := range parts {
				parts[i] = ratio
			}
			args = append(args, "-mg", strconv.Itoa(mg), "--tensor-split", strings.Join(parts, ","))
		} else {
			args = append(args, "-mg", "0")
		}
		spec.Env = append(spec.Env, gpuEnv+"="+strings.Join(intsToStrings(conf.GPUIDs), ","))
		if gpuEnv == "CUDA_VISIBLE_DEVICES" {
			// CUDA numbers devices fastest-first by default; match nvidia-smi's
			// PCI-bus order, which is what the dashboard and gpu_ids use.
			spec.Env = append(spec.Env, "CUDA_DEVICE_ORDER=PCI_BUS_ID")
		}
	}

	if cacheK != "" {
		args = append(args, "-ctk", cacheK)
	}
	if cacheV != "" {
		args = append(args, "-ctv", cacheV)
	}
	if jinja {
		args = append(args, "--jinja")
	}
	args = append(args, "--metrics", "--log-verbosity", "2")
	if docModel {
		// -c and -ngl are set, so --fit's dry run (0.65 s a load on an
		// older GPU) changes nothing.
		args = append(args, "-fit", "off")
	}
	// The build is read before the start (Manager.primeBuild); one known to
	// be older than -lm gets no flag rather than failing to start.
	if loadMode != "" && !hasLoadModeArg(extraArgs) {
		if b, ok := cachedBuild(spec.bin); ok && b > 0 && b < minLoadModeBuild {
			spec.warnings = append(spec.warnings, fmt.Sprintf("load_mode %s not passed: llama-server build %d is older than b%d, which added -lm", loadMode, b, minLoadModeBuild))
		} else {
			args = append(args, "-lm", loadMode)
		}
	}
	// The alias is the model id llama-server reports, so /v1 answers carry
	// the instance name apps asked for, not the GGUF file name.
	if conf.Name != "" && !slices.ContainsFunc(extraArgs, func(a string) bool { return a == "-a" || a == "--alias" || strings.HasPrefix(a, "--alias=") }) {
		args = append(args, "--alias", conf.Name)
	}
	spec.Args = append(args, extraArgs...)
	if docModel {
		spec.Args = keepLastArgs(spec.Args, config.DocArgFlags)
	}
	return spec, nil
}

// quantFileRe takes the quant tag at the end of a GGUF name, after a "-" or
// "." separator (Model-Q4_K_M.gguf, llama-2-7b.Q4_K_M.gguf), keeping unsloth's
// "UD-" prefix so UD-Q4_K_XL and Q4_K_XL stay distinct choices.
var quantFileRe = regexp.MustCompile(`[-.]((?:UD-)?[A-Za-z0-9_]+)\.gguf$`)

// QuantToken extracts the downloadable quant label from a GGUF rfilename, e.g.
//
//	UD-Q4_K_XL/Model-UD-Q4_K_XL-00001-of-00003.gguf -> "UD-Q4_K_XL"
//	Model-Q8_0.gguf                                  -> "Q8_0"
//	llama-2-7b.Q4_K_M.gguf                           -> "Q4_K_M"
//
// It strips any -NNNNN-of-NNNNN split suffix first so a sharded quant yields
// the same token as a single-file one (otherwise every split model would list
// its shard count, "00003", as a quant). Returns "" when there is no
// recognizable quant, and for vision projectors, which aren't models.
func QuantToken(rfilename string) string {
	if IsProjector(rfilename) {
		return ""
	}
	base := strings.TrimSuffix(ModelPartRe.ReplaceAllString(rfilename, ""), ".gguf")
	m := quantFileRe.FindStringSubmatch(base + ".gguf")
	if len(m) < 2 {
		return ""
	}
	return m[1]
}

// IsProjector reports whether a GGUF is a multimodal projector (mmproj-*.gguf),
// which llama-server loads with --mmproj, never as the model itself.
func IsProjector(rfilename string) bool {
	return strings.HasPrefix(strings.ToLower(path.Base(rfilename)), "mmproj")
}

// ModelPartRe matches the multi-part suffix llama.cpp uses for split GGUFs,
// e.g. -00001-of-00002.gguf. Only the first part is loadable directly;
// llama-server reads the remaining parts itself.
var ModelPartRe = regexp.MustCompile(`-(\d{5})-of-(\d{5})\.gguf$`)

// IsListedPart reports whether a .gguf file should appear as a model: single
// files and the first part of a split model do, later parts don't.
func IsListedPart(name string) bool {
	m := ModelPartRe.FindStringSubmatch(name)
	return m == nil || m[1] == "00001"
}

// ModelParts returns every file of the model at path: all parts of a split
// GGUF (whichever part path names), or just path for a single file.
func ModelParts(path string) []string {
	m := ModelPartRe.FindStringSubmatch(filepath.Base(path))
	if m == nil {
		return []string{path}
	}
	n, _ := strconv.Atoi(m[2])
	prefix := strings.TrimSuffix(path, m[0])
	parts := make([]string, 0, n)
	for i := 1; i <= n; i++ {
		parts = append(parts, fmt.Sprintf("%s-%05d-of-%s.gguf", prefix, i, m[2]))
	}
	return parts
}

// LegacyLlamaCacheDirs are llama.cpp's own flat caches (llama-server -hf),
// LLAMA_CACHE first when set, so models there are listed and deletable.
func LegacyLlamaCacheDirs() []string {
	home, _ := os.UserHomeDir()
	var dirs []string
	if env := os.Getenv("LLAMA_CACHE"); env != "" {
		dirs = append(dirs, filepath.Clean(env))
	}
	switch runtime.GOOS {
	case "darwin":
		dirs = append(dirs, filepath.Join(home, "Library", "Caches", "llama.cpp"))
	case "windows":
		if local := os.Getenv("LOCALAPPDATA"); local != "" {
			dirs = append(dirs, filepath.Join(local, "llama.cpp"))
		}
		dirs = append(dirs, filepath.Join(home, "AppData", "Local", "llama.cpp"))
	default:
		if xdg := os.Getenv("XDG_CACHE_HOME"); xdg != "" {
			dirs = append(dirs, filepath.Join(xdg, "llama.cpp"))
		}
		dirs = append(dirs, filepath.Join(home, ".cache", "llama.cpp"))
	}
	return dirs
}
