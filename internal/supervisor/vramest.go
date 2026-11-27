package supervisor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/logring"
	"github.com/tokenetic-ai/ai-hub/internal/procgroup"
)

// How much VRAM a launch config needs on each of its GPUs. Sources, best
// first: what it really used after its last start (measured, model_runs),
// llama-server's own dry run (the router's "measure" role, llama.cpp b11930+),
// llama-fit-params next to server_bin, the presets' figures for sd-server and
// the voice models, and a rough guess from the file size.

const (
	SrcMeasured  = "measured"
	SrcEstimate  = "estimate"
	srcFitParams = "fit-params"
	srcPreset    = "preset"
	srcRough     = "rough"
)

// Vars so tests can shorten them.
var (
	MeasureTimeout   = 120 * time.Second
	FitParamsTimeout = 60 * time.Second
	versionTimeout   = 10 * time.Second
	// roughRetry is how long a rough guess is kept before trying the better
	// sources again (the GPU may have been busy, the binary replaced).
	roughRetry = time.Hour
)

const (
	measureMinBuild       = 11930 // the router's measure role, 2026-10-27
	roughOverheadMB int64 = 1536
	// The measure role's line on stdout (tools/server/server-common.h).
	measureLinePrefix = "cmd_child_to_router:state:"
)

// MemParts is one GPU's share, in MiB.
type MemParts struct {
	Model   int64 `json:"model"`
	Context int64 `json:"context"`
	Compute int64 `json:"compute"`
	Mmproj  int64 `json:"mmproj,omitempty"`
}

func (p MemParts) total() int64 { return p.Model + p.Context + p.Compute + p.Mmproj }

func (p *MemParts) add(q MemParts) {
	p.Model += q.Model
	p.Context += q.Context
	p.Compute += q.Compute
	p.Mmproj += q.Mmproj
}

// memEstimate is what a config needs per GPU index, in MiB.
type memEstimate struct {
	Need      map[int]int64    `json:"need,omitempty"`
	Breakdown map[int]MemParts `json:"breakdown,omitempty"`
	// Source is one of the src* names; empty when nothing is known (Note says why).
	Source string `json:"source,omitempty"`
	Note   string `json:"note,omitempty"`
	At     int64  `json:"at,omitempty"`
}

func (e memEstimate) Known() bool { return e.Source != "" && len(e.Need) > 0 }

func (e memEstimate) TotalMB() int64 {
	var t int64
	for _, v := range e.Need {
		t += v
	}
	return t
}

func estimateFrom(parts map[int]MemParts, source, note string) memEstimate {
	e := memEstimate{Need: map[int]int64{}, Breakdown: parts, Source: source, Note: note, At: time.Now().Unix()}
	for g, p := range parts {
		e.Need[g] = p.total()
	}
	return e
}

// toMiB converts bytes to MiB, rounding up.
func toMiB(b int64) int64 {
	if b <= 0 {
		return 0
	}
	return (b + (1<<20 - 1)) >> 20
}

// launchIdent is what a config's VRAM depends on: the binary, the model
// file(s), the arguments that matter and the GPUs, hashed.
type launchIdent struct {
	Hash   string
	spec   launchSpec // llama-server configs only
	model  string     // the model file (first part of a split one)
	mmproj string     // a projector llama-server loads onto the first GPU
	Ok     bool
	note   string // why ok is false
}

// Identify builds conf's launch and hashes what its memory depends on. The
// image, voice and Docs models are identified by their preset and binary:
// some launches can't be built without side effects (audiocpp's config
// file), and their figure is the preset's until a run is measured.
func Identify(conf config.InstanceConf, cfg *config.Config) launchIdent {
	if presetRole(conf.Role) {
		return serviceIdent(conf, cfg)
	}
	spec, err := BuildLaunch(conf, cfg)
	if err != nil {
		return launchIdent{note: err.Error()}
	}
	return identifySpec(conf, spec)
}

// presetRole: the instance's VRAM figure comes from its preset.
func presetRole(role string) bool {
	return role == config.RoleImageGen || role == config.RoleSpeech || IsDocRole(role)
}

func serviceIdent(conf config.InstanceConf, cfg *config.Config) launchIdent {
	cfg.Mu.RLock()
	bin := cfg.ImageGeneration.ServerBin
	switch {
	case conf.Role == config.RoleSpeech:
		bin = cfg.TextToSpeech.ServerBin
		if e, ok := cfg.TextToSpeech.EntryFor(conf.Name); ok && e.Preset.Engine != config.EngineAudioCpp {
			bin = cfg.ServerBin
		}
	case IsDocRole(conf.Role):
		bin = cfg.ServerBin
	}
	backend := cfg.GPUBackend
	cfg.Mu.RUnlock()
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%s\x00%s\x00%v\x00%s\x00", conf.Role, conf.Name, conf.Model, conf.GPUIDs, backend)
	if conf.ExtraArgs != nil {
		fmt.Fprintf(h, "%q\x00", *conf.ExtraArgs)
	}
	if IsDocRole(conf.Role) && conf.ContextLength != nil {
		fmt.Fprintf(h, "c%d\x00", *conf.ContextLength)
	}
	hashFile(h, bin)
	return launchIdent{Hash: hex.EncodeToString(h.Sum(nil))[:32], Ok: true}
}

func identifySpec(conf config.InstanceConf, spec launchSpec) launchIdent {
	id := launchIdent{spec: spec}
	h := sha256.New()
	hashFile(h, spec.bin)
	hfRef := config.ArgValue(spec.Args, "-hf", "--hf-repo")
	if m := config.ArgValue(spec.Args, "-m", "--model"); m != "" {
		id.model = m
	} else if hfRef != "" {
		p, ok := resolveHFModel(hfRef)
		if !ok {
			id.note = "unknown until the model is downloaded"
			return id
		}
		id.model = p
		fmt.Fprintf(h, "hf:%s\x00", hfRef)
	}
	if id.model == "" {
		id.note = "no model in the launch arguments"
		return id
	}
	for _, part := range ModelParts(id.model) {
		if _, err := os.Stat(part); err != nil {
			id.note = "model file " + part + " not found"
			return id
		}
		hashFile(h, part)
	}
	id.mmproj = projectorFor(spec.Args, id.model, hfRef)
	if id.mmproj != "" {
		hashFile(h, id.mmproj)
	}
	for _, a := range hashedArgs(spec.Args) {
		fmt.Fprintf(h, "%s\x00", a)
	}
	for _, e := range spec.Env {
		fmt.Fprintf(h, "env:%s\x00", e)
	}
	fmt.Fprintf(h, "gpus:%v", conf.GPUIDs)
	id.Hash = hex.EncodeToString(h.Sum(nil))[:32]
	id.Ok = true
	return id
}

func hashFile(h hash.Hash, path string) {
	fmt.Fprintf(h, "file:%s\x00", path)
	if fi, err := os.Stat(path); err == nil && fi.Mode().IsRegular() {
		fmt.Fprintf(h, "%d\x00%d\x00", fi.Size(), fi.ModTime().UnixNano())
	}
}

// hashedArgs drops what doesn't change memory: where it listens, its name and
// how it reads the file (the load mode).
func hashedArgs(args []string) []string {
	var out []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch a {
		case "--port", "--host", "--alias", "-a", "-lm", "--load-mode":
			i++
			continue
		}
		if strings.HasPrefix(a, "--port=") || strings.HasPrefix(a, "--host=") || strings.HasPrefix(a, "--alias=") || strings.HasPrefix(a, "--load-mode=") {
			continue
		}
		out = append(out, a)
	}
	return out
}

// setArg replaces the value of flag in args, or appends it.
func setArg(args []string, flag, value string) []string {
	out := append([]string(nil), args...)
	found := false
	for i := 0; i < len(out); i++ {
		if out[i] == flag && i+1 < len(out) {
			out[i+1] = value
			found = true
			i++
		} else if strings.HasPrefix(out[i], flag+"=") {
			out[i] = flag + "=" + value
			found = true
		}
	}
	if !found {
		out = append(out, flag, value)
	}
	return out
}

// resolveHFModel finds the file llama-server -hf owner/repo[:QUANT] loads,
// in the HF hub cache or llama.cpp's own flat cache. With no quant it
// prefers Q4_K_M, llama.cpp's default.
func resolveHFModel(ref string) (string, bool) {
	repo, quant, _ := strings.Cut(ref, ":")
	if config.ValidateRepo(repo) != nil || config.ValidateQuant(quant) != nil {
		return "", false
	}
	var cands []string
	snaps := filepath.Join(config.HuggingfaceHubDir(), "models--"+strings.ReplaceAll(repo, "/", "--"), "snapshots")
	_ = filepath.WalkDir(snaps, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && isModelGGUF(d.Name()) {
			cands = append(cands, p)
		}
		return nil
	})
	prefix := strings.ReplaceAll(repo, "/", "_") + "_"
	for _, dir := range LegacyLlamaCacheDirs() {
		ents, _ := os.ReadDir(dir)
		for _, e := range ents {
			if !e.IsDir() && strings.HasPrefix(e.Name(), prefix) && isModelGGUF(strings.TrimPrefix(e.Name(), prefix)) {
				cands = append(cands, filepath.Join(dir, e.Name()))
			}
		}
	}
	sort.Strings(cands)
	pick := func(q string) string {
		for _, c := range cands {
			if strings.EqualFold(QuantToken(filepath.Base(c)), q) {
				if _, err := os.Stat(c); err == nil {
					return c
				}
			}
		}
		return ""
	}
	if quant != "" {
		p := pick(quant)
		return p, p != ""
	}
	if p := pick("Q4_K_M"); p != "" {
		return p, true
	}
	for _, c := range cands {
		if _, err := os.Stat(c); err == nil {
			return c, true
		}
	}
	return "", false
}

func isModelGGUF(name string) bool {
	return strings.HasSuffix(name, ".gguf") && IsListedPart(name) && !IsProjector(name)
}

// projectorFor is the mmproj file llama-server puts on the first GPU: the one
// --mmproj names, or for -hf the one beside the model in the cache (it
// downloads it with the model unless --no-mmproj).
func projectorFor(args []string, model, hfRef string) string {
	if config.HasArg(args, "--no-mmproj-offload") {
		return ""
	}
	if p := config.ArgValue(args, "--mmproj", "-mm"); p != "" {
		return p
	}
	if hfRef == "" || config.HasArg(args, "--no-mmproj", "--no-mmproj-auto") || model == "" {
		return ""
	}
	dirs := []string{filepath.Dir(model)}
	// A quant in a subfolder (UD-Q4_K_XL/...) has its projector at the
	// snapshot's top.
	for d := filepath.Dir(model); filepath.Dir(d) != d; d = filepath.Dir(d) {
		if filepath.Base(filepath.Dir(d)) == "snapshots" {
			if d != dirs[0] {
				dirs = append(dirs, d)
			}
			break
		}
	}
	// llama.cpp's flat cache keeps every repo in one folder as owner_repo_file.
	repo, _, _ := strings.Cut(hfRef, ":")
	flat := strings.ReplaceAll(repo, "/", "_") + "_"
	if !strings.HasPrefix(filepath.Base(model), flat) {
		flat = ""
	}
	var found []string
	for _, d := range dirs {
		ents, _ := os.ReadDir(d)
		for _, e := range ents {
			n := e.Name()
			if e.IsDir() || !strings.HasSuffix(n, ".gguf") || !strings.HasPrefix(n, flat) || !IsProjector(strings.TrimPrefix(n, flat)) {
				continue
			}
			found = append(found, filepath.Join(d, n))
		}
	}
	if len(found) == 0 {
		return ""
	}
	sort.Strings(found)
	// F16 rather than BF16: some older GPUs have no BF16 math.
	for _, f := range found {
		if n := strings.ToLower(filepath.Base(f)); strings.Contains(n, "f16") && !strings.Contains(n, "bf16") {
			return f
		}
	}
	return found[0]
}

// fileMB is a file's size in MiB, all parts of a split model included.
func fileMB(path string) int64 {
	var total int64
	for _, p := range ModelParts(path) {
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() {
			total += fi.Size()
		}
	}
	return toMiB(total)
}

// addMmproj puts the projector (its file size + 10%) on the first GPU, where
// llama-server loads it.
func addMmproj(parts map[int]MemParts, id launchIdent, gpus []int) {
	if id.mmproj == "" || len(gpus) == 0 {
		return
	}
	mb := fileMB(id.mmproj) * 11 / 10
	if mb == 0 {
		return
	}
	p := parts[gpus[0]]
	p.Mmproj += mb
	parts[gpus[0]] = p
}

// runEstimate goes down the sources for a llama-server config: the measure
// role, llama-fit-params, then a rough guess. It never fails; the note says
// why the better sources weren't used.
func (v *vramState) runEstimate(ctx context.Context, conf config.InstanceConf, id launchIdent) memEstimate {
	var notes []string
	parts, err := v.measureRole(ctx, id, conf.GPUIDs)
	source := SrcEstimate
	if err != nil {
		notes = append(notes, "llama-server: "+err.Error())
		parts, err = v.fitParams(ctx, id, conf.GPUIDs)
		source = srcFitParams
		if err != nil {
			notes = append(notes, "llama-fit-params: "+err.Error())
			parts, source = roughParts(id, conf.GPUIDs), srcRough
		}
	}
	addMmproj(parts, id, conf.GPUIDs)
	return estimateFrom(parts, source, strings.Join(notes, "; "))
}

// roughParts is the model file split evenly over the GPUs plus 1.5 GB for
// context and compute buffers.
func roughParts(id launchIdent, gpus []int) map[int]MemParts {
	parts := map[int]MemParts{}
	n := int64(len(gpus))
	if n == 0 {
		return parts
	}
	size := fileMB(id.model)
	for _, g := range gpus {
		parts[g] = MemParts{Model: size / n, Compute: roughOverheadMB / n}
	}
	return parts
}

var (
	buildNumRe    = regexp.MustCompile(`\(build (\d+)`)
	oldBuildNumRe = regexp.MustCompile(`(?m)^version:\s*(\d+)\s*\(`)
)

// parseBuild reads "version: 0.8.0 (build 11960, commit abc)" (2026) and the
// older "version: 4589 (a1b2c3d4)". 0 when it doesn't say, and for build 1
// too: a shallow clone of any age reports that.
func parseBuild(out string) int {
	for _, re := range []*regexp.Regexp{buildNumRe, oldBuildNumRe} {
		if m := re.FindStringSubmatch(out); m != nil {
			if n, _ := strconv.Atoi(m[1]); n > 1 {
				return n
			}
			return 0
		}
	}
	return 0
}

// memReport is one side ("min" or "max") of the measure role's payload.
type memReport struct {
	NCtx    int `json:"n_ctx"`
	Devices []struct {
		Kind    string `json:"kind"`
		Name    string `json:"name"`
		Total   int64  `json:"total"`
		Free    int64  `json:"free"`
		Model   int64  `json:"model"`
		Context int64  `json:"context"`
		Compute int64  `json:"compute"`
	} `json:"devices"`
}

var deviceNumRe = regexp.MustCompile(`(\d+)$`)

// deviceSlot is the position of a backend device (ROCm1, Vulkan0, CUDA2,
// MTL0) among the instance's GPUs: the visibility variable renumbers them
// from 0 in gpu_ids order.
func deviceSlot(name string, n int) int {
	m := deviceNumRe.FindStringSubmatch(name)
	if m == nil {
		if n == 1 {
			return 0
		}
		return -1
	}
	i, _ := strconv.Atoi(m[1])
	if i >= n {
		return -1
	}
	return i
}

func (r memReport) parts(gpus []int) (map[int]MemParts, error) {
	parts := map[int]MemParts{}
	for _, d := range r.Devices {
		if d.Kind != "device" {
			continue
		}
		i := deviceSlot(d.Name, len(gpus))
		if i < 0 {
			continue
		}
		p := parts[gpus[i]]
		p.add(MemParts{Model: toMiB(d.Model), Context: toMiB(d.Context), Compute: toMiB(d.Compute)})
		parts[gpus[i]] = p
	}
	if len(parts) == 0 {
		return nil, errors.New("it reported no GPU")
	}
	return parts, nil
}

// parseMeasureOutput finds the measure role's line in stdout.
func parseMeasureOutput(out []byte, gpus []int) (map[int]MemParts, error) {
	for _, line := range bytes.Split(out, []byte("\n")) {
		rest, ok := bytes.CutPrefix(bytes.TrimSpace(line), []byte(measureLinePrefix))
		if !ok {
			continue
		}
		var msg struct {
			State   string `json:"state"`
			Payload struct {
				Result string     `json:"result"`
				Error  string     `json:"error"`
				Min    *memReport `json:"min"`
				Max    *memReport `json:"max"`
			} `json:"payload"`
		}
		if err := json.Unmarshal(rest, &msg); err != nil {
			return nil, fmt.Errorf("unreadable measurement: %v", err)
		}
		if msg.State != "measuring" {
			continue
		}
		switch msg.Payload.Result {
		case "measured":
			// With -c pinned min and max are the same; max is the safe side.
			r := msg.Payload.Max
			if r == nil {
				r = msg.Payload.Min
			}
			if r == nil {
				return nil, errors.New("the measurement has no sizes")
			}
			return r.parts(gpus)
		case "failed":
			return nil, fmt.Errorf("couldn't measure: %s", strings.TrimSpace(msg.Payload.Error))
		default:
			return nil, fmt.Errorf("unknown measurement result %q", msg.Payload.Result)
		}
	}
	return nil, errNoMeasurement
}

var errNoMeasurement = errors.New("no measurement")

// measureRole runs server_bin with the instance's exact arguments in the
// router's measure role: it sizes the model, context and compute buffers per
// device without loading weights, prints one line and exits. An older build
// ignores the role and would start a real server, so it is given a port this
// manager holds: llama-server binds before loading the model and exits when
// it can't.
func (v *vramState) measureRole(ctx context.Context, id launchIdent, gpus []int) (map[int]MemParts, error) {
	if b := readBuild(ctx, id.spec.bin); b > 0 && b < measureMinBuild {
		return nil, fmt.Errorf("build %d is older than b%d, which measures without loading", b, measureMinBuild)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	defer ln.Close()
	port := strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
	args := setArg(setArg(id.spec.Args, "--port", port), "--host", "127.0.0.1")
	args = append(args, "--offline")
	env := append(append([]string{}, id.spec.Env...), "LLAMA_SERVER_ROUTER_PORT="+port, "LLAMA_SERVER_CHILD_ROLE=measure")
	out, tail, err := runCapped(ctx, id.spec.bin, args, env, MeasureTimeout)
	if errors.Is(err, context.DeadlineExceeded) {
		return nil, fmt.Errorf("measuring took longer than %s", MeasureTimeout)
	}
	parts, perr := parseMeasureOutput(out, gpus)
	if errors.Is(perr, errNoMeasurement) {
		msg := fmt.Sprintf("no measurement (it needs llama.cpp b%d or newer)", measureMinBuild)
		if tail != "" {
			msg += ": " + tail
		}
		return nil, errors.New(msg)
	}
	return parts, perr
}

// fitParamsBin is llama-fit-params next to server_bin (derived from it, and
// a new server_bin needs the admin's password, so nothing else can choose
// what runs).
func (v *vramState) fitParamsBin(serverBin string) string {
	return filepath.Join(filepath.Dir(serverBin), "llama-fit-params")
}

var (
	fitValueArgs = map[string]bool{"-c": true, "--ctx-size": true, "-ngl": true, "--gpu-layers": true, "--n-gpu-layers": true,
		"-ctk": true, "--cache-type-k": true, "-ctv": true, "--cache-type-v": true, "-mg": true, "--main-gpu": true,
		"-ts": true, "--tensor-split": true, "-sm": true, "--split-mode": true, "-fa": true, "--flash-attn": true,
		"-b": true, "--batch-size": true, "-ub": true, "--ubatch-size": true, "-np": true, "--parallel": true,
		"-ot": true, "--override-tensor": true, "-ncmoe": true, "--n-cpu-moe": true}
	fitFlagArgs    = map[string]bool{"-cmoe": true, "--cpu-moe": true, "-nkvo": true, "--no-kv-offload": true, "--swa-full": true}
	fitMinimalArgs = map[string]bool{"-c": true, "--ctx-size": true, "-ngl": true, "--gpu-layers": true, "--n-gpu-layers": true,
		"-ctk": true, "--cache-type-k": true, "-ctv": true, "--cache-type-v": true, "-mg": true, "--main-gpu": true, "-ts": true, "--tensor-split": true}
	fitLineRe = regexp.MustCompile(`^(\S+)\s+(\d+)\s+(\d+)\s+(\d+)\s*$`)
)

// fitArgs keeps the arguments llama-fit-params understands that change
// memory. It reads only -m (no -hf, --mmproj or -kvu).
func fitArgs(args []string, model string, minimal bool) []string {
	out := []string{"-m", model}
	for i := 0; i < len(args); i++ {
		a := args[i]
		name, _, inline := strings.Cut(a, "=")
		switch {
		case fitValueArgs[name] && (!minimal || fitMinimalArgs[name]):
			if inline {
				out = append(out, a)
			} else if i+1 < len(args) {
				out = append(out, a, args[i+1])
				i++
			}
		case fitValueArgs[name]:
			if !inline {
				i++
			}
		case fitFlagArgs[a] && !minimal:
			out = append(out, a)
		}
	}
	return append(out, "--fit-print", "on")
}

func parseFitPrint(out []byte, gpus []int) (map[int]MemParts, error) {
	parts := map[int]MemParts{}
	for _, line := range strings.Split(string(out), "\n") {
		m := fitLineRe.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil || strings.EqualFold(m[1], "Host") {
			continue
		}
		i := deviceSlot(m[1], len(gpus))
		if i < 0 {
			continue
		}
		n := func(s string) int64 { x, _ := strconv.ParseInt(s, 10, 64); return x }
		p := parts[gpus[i]]
		p.add(MemParts{Model: n(m[2]), Context: n(m[3]), Compute: n(m[4])})
		parts[gpus[i]] = p
	}
	if len(parts) == 0 {
		return nil, errors.New("it printed no device sizes")
	}
	return parts, nil
}

// fitParams asks llama-fit-params --fit-print on. It approximates the server
// (its -np is plain n_parallel); the projector is added by the caller.
func (v *vramState) fitParams(ctx context.Context, id launchIdent, gpus []int) (map[int]MemParts, error) {
	bin := v.fitParamsBin(id.spec.bin)
	if fi, err := os.Stat(bin); err != nil || fi.IsDir() {
		return nil, errors.New("not installed next to server_bin")
	}
	var lastErr error
	for _, minimal := range []bool{false, true} {
		out, tail, err := runCapped(ctx, bin, fitArgs(id.spec.Args, id.model, minimal), id.spec.Env, FitParamsTimeout)
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, fmt.Errorf("took longer than %s", FitParamsTimeout)
		}
		parts, perr := parseFitPrint(out, gpus)
		if perr == nil {
			return parts, nil
		}
		lastErr = perr
		if tail != "" {
			lastErr = fmt.Errorf("%v: %s", perr, tail)
		}
	}
	return nil, lastErr
}

// runCapped runs bin in its own process group with a timeout, killing the
// whole group when it runs out. It returns stdout (at most 1 MiB) and the
// last non-empty stderr line.
func runCapped(ctx context.Context, bin string, args, env []string, timeout time.Duration) ([]byte, string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.Command(bin, args...)
	cmd.Env = append(cmd.Environ(), env...)
	stdout := &cappedBuffer{max: 1 << 20}
	var tail string
	errw := &logring.LineWriter{Add: func(l string) {
		if l = strings.TrimSpace(l); l != "" {
			tail = l
		}
	}}
	cmd.Stdout, cmd.Stderr = stdout, errw
	cmd.WaitDelay = 2 * time.Second
	procgroup.SetProcAttrs(cmd)
	if err := cmd.Start(); err != nil {
		return nil, "", err
	}
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			procgroup.KillGroup(cmd.Process)
		case <-done:
		}
	}()
	err := cmd.Wait()
	close(done)
	procgroup.KillGroup(cmd.Process)
	errw.Flush()
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	if len(tail) > 300 {
		tail = tail[:300] + "..."
	}
	return stdout.Bytes(), tail, err
}

type cappedBuffer struct {
	bytes.Buffer
	max int
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if room := b.max - b.Len(); room > 0 {
		if len(p) > room {
			b.Buffer.Write(p[:room])
		} else {
			b.Buffer.Write(p)
		}
	}
	return len(p), nil
}

// presetEstimate is an image, voice or Docs preset's VRAM figure from its
// README table, per GPU in gpu_ids order.
func presetEstimate(conf config.InstanceConf, cfg *config.Config) (memEstimate, bool) {
	cfg.Mu.RLock()
	gen, tts, docs := cfg.ImageGeneration, cfg.TextToSpeech, cfg.Docs
	cfg.Mu.RUnlock()
	var mbs []int
	switch conf.Role {
	case config.RoleDocEmbed, config.RoleDocRerank:
		if e, ok := docs.Model(conf.Name); ok && e.Preset.VRAMMB > 0 {
			mbs = []int{e.Preset.VRAMMB}
		}
	case config.RoleImageGen:
		if e, ok := gen.EntryFor(conf.Name); ok {
			mbs = e.Preset.VRAMMB
		}
	case config.RoleSpeech:
		if e, ok := tts.EntryFor(conf.Name); ok && e.Preset.VRAMMB > 0 {
			mbs = []int{e.Preset.VRAMMB}
		}
	}
	if len(mbs) == 0 || len(conf.GPUIDs) == 0 {
		return memEstimate{}, false
	}
	parts := map[int]MemParts{}
	for i, mb := range mbs {
		g := conf.GPUIDs[min(i, len(conf.GPUIDs)-1)]
		p := parts[g]
		p.Model += int64(mb)
		parts[g] = p
	}
	return estimateFrom(parts, srcPreset, ""), true
}
