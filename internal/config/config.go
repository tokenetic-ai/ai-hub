package config

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

type Config struct {
	ServerBin           string   `yaml:"server_bin" json:"server_bin"`
	ManagerPort         int      `yaml:"manager_port" json:"manager_port"`
	RestartDelay        Duration `yaml:"restart_delay" json:"restart_delay"`
	MaxRestarts         int      `yaml:"max_restarts" json:"max_restarts"`
	HealthCheckInterval Duration `yaml:"health_check_interval" json:"health_check_interval"`
	HealthCheckTimeout  Duration `yaml:"health_check_timeout" json:"health_check_timeout"`
	UnhealthyAfter      int      `yaml:"unhealthy_after" json:"unhealthy_after"`
	GPUBackend          string   `yaml:"gpu_backend" json:"gpu_backend"`
	Host                string   `yaml:"host" json:"host"`
	NGL                 int      `yaml:"ngl" json:"ngl"`
	MainGPU             int      `yaml:"main_gpu" json:"main_gpu"`
	ContextLength       int      `yaml:"context_length" json:"context_length"`
	CacheTypeK          string   `yaml:"cache_type_k" json:"cache_type_k"`
	CacheTypeV          string   `yaml:"cache_type_v" json:"cache_type_v"`
	Jinja               bool     `yaml:"jinja" json:"jinja"`
	ExtraArgs           []string `yaml:"extra_args" json:"extra_args"`
	ModelDirs           []string `yaml:"model_dirs" json:"model_dirs"`
	AllowedHosts        []string `yaml:"allowed_hosts" json:"allowed_hosts"`
	// VRAMMarginMB is kept free on every GPU when checking whether a model
	// fits before it starts.
	VRAMMarginMB int `yaml:"vram_margin_mb" json:"vram_margin_mb"`
	// LoadMode is llama-server's -lm for every instance that doesn't set its
	// own: default (no flag), mmap, none or dio.
	LoadMode string `yaml:"load_mode,omitempty" json:"load_mode"`
	// RAMCache keeps on-request models' files in host RAM (Linux).
	RAMCache RAMCacheConf `yaml:"ram_cache,omitempty" json:"ram_cache"`
	// MCP lists MCP servers for the chat's tools. It names programs to exec
	// and where tool calls go, so adding or changing one in Settings (or an
	// import) asks for the admin's password.
	MCP MCPConf `yaml:"mcp,omitempty" json:"mcp"`
	// APIKeys guard the OpenAI-compatible /v1 API. Empty accepts any key, or
	// none, from this network (never from the internet).
	APIKeys []APIKey `yaml:"api_keys,omitempty" json:"api_keys"`
	// DefaultModel answers /v1 requests for a model that isn't one of ours,
	// for apps with fixed model names (gpt-4o...). Empty refuses them.
	DefaultModel string `yaml:"default_model,omitempty" json:"default_model"`
	// CORSOrigins are the web pages allowed to call /v1 from a browser. It
	// widens who can use the API, so it is set in the network section, which
	// asks for the admin's password.
	CORSOrigins []string `yaml:"cors_origins,omitempty" json:"cors_origins"`
	// Chat is the general chat settings: every chat in the UI uses them
	// unless its own Chat settings set something else.
	Chat ChatConf `yaml:"chat,omitempty" json:"chat"`
	// Tika decides where documents attached in the chat are sent to be read,
	// so an address on another machine asks for the admin's password.
	Tika TikaConf `yaml:"tika,omitempty" json:"tika"`
	// Cloud decides where chats that pick a cloud model are sent; a new
	// address asks for the admin's password, like tika's.
	Cloud CloudConf `yaml:"cloud,omitempty" json:"cloud"`
	// WebTools are the chat's built-in web tools (web_search, fetch_url).
	// They decide where users' queries go and which private addresses pages
	// may come from, so those changes ask for the admin's password.
	WebTools WebToolsConf `yaml:"web_tools,omitempty" json:"web_tools"`
	// Crawler is a headless Chrome for pages that need one, site APIs and an API for apps (crawler.go). All
	// off until the admin turns it on.
	Crawler CrawlerConf `yaml:"crawler,omitempty" json:"crawler"`
	// ImageRecognition runs a small vision model that describes attached
	// images for chat models that can't see.
	ImageRecognition ImageRecConf `yaml:"image_recognition,omitempty" json:"image_recognition"`
	// ImageGeneration runs stable-diffusion.cpp's sd-server, one per image
	// Model, which the chat uses to make pictures. A new sd-server program
	// asks for the admin's password.
	ImageGeneration ImageGenConf `yaml:"image_generation,omitempty" json:"image_generation"`
	// TextToSpeech runs the voice models that read chat replies aloud. A new
	// audiocpp_server program asks for the admin's password.
	TextToSpeech SpeechConf `yaml:"text_to_speech,omitempty" json:"text_to_speech"`
	// PromptEnhancer runs an LLM that expands short image prompts in the
	// chat: the image reader's, or one more llama-server of its own.
	PromptEnhancer PromptEnhancerConf `yaml:"prompt_enhancer,omitempty" json:"prompt_enhancer"`
	// PublicAPI opens /v1 to the internet through Tailscale Funnel. It
	// decides who outside this network can reach the models, so turning it on
	// asks for the admin's password.
	PublicAPI PublicAPIConf `yaml:"public_api,omitempty" json:"public_api"`
	// Docs is projects of documents to chat with: how much each may keep,
	// and the search models.
	Docs DocsConf `yaml:"docs,omitempty" json:"docs"`
	// OnDemand loads models set to load: on_demand when a request needs them
	// and unloads them when idle. A normal setting (Settings).
	OnDemand OnDemandConf `yaml:"on_demand" json:"on_demand"`
	// Updates is the daily check for a new AI Hub release (on unless turned
	// off); it applies at once, like the settings below.
	Updates UpdatesConf `yaml:"updates,omitempty" json:"updates"`
	// Backup is the nightly backup (Settings → Backup); a new folder asks
	// for the admin's password. It applies at once.
	Backup    BackupConf     `yaml:"backup,omitempty" json:"backup"`
	Instances []InstanceConf `yaml:"instances" json:"instances"`

	Mu   sync.RWMutex `yaml:"-" json:"-"`
	Path string       `yaml:"-" json:"-"`
	// diskSum is the checksum of config.yaml as last loaded or written. A save
	// refuses to overwrite a file that no longer matches it (hand-edited since).
	diskSum *[sha256.Size]byte
}

type InstanceConf struct {
	Name string `yaml:"name" json:"name"`
	// Label is what the chat shows for this model ("Assistant"); the name
	// stays its id on /v1 and in saved chats. "" shows the name.
	Label         string    `yaml:"label,omitempty" json:"label,omitempty"`
	Model         string    `yaml:"model" json:"model"`
	Port          int       `yaml:"port" json:"port"`
	GPUIDs        []int     `yaml:"gpu_ids" json:"gpu_ids"`
	AutoStart     bool      `yaml:"auto_start" json:"auto_start"`
	NGL           *int      `yaml:"ngl,omitempty" json:"ngl,omitempty"`
	ContextLength *int      `yaml:"context_length,omitempty" json:"context_length,omitempty"`
	CacheTypeK    *string   `yaml:"cache_type_k,omitempty" json:"cache_type_k,omitempty"`
	CacheTypeV    *string   `yaml:"cache_type_v,omitempty" json:"cache_type_v,omitempty"`
	Jinja         *bool     `yaml:"jinja,omitempty" json:"jinja,omitempty"`
	ExtraArgs     *[]string `yaml:"extra_args,omitempty" json:"extra_args,omitempty"`
	// Load is always, on_demand or manual; empty derives it from AutoStart
	// (true: always, false: manual), so old configs keep working.
	Load string `yaml:"load,omitempty" json:"load,omitempty"`
	// IdleUnload overrides on_demand.idle_unload for this instance (0 = never).
	IdleUnload *Duration `yaml:"idle_unload,omitempty" json:"idle_unload,omitempty"`
	// Preload makes an on-request model a home model: loaded at boot and
	// again when its GPUs have been free for on_demand.preload_after; it
	// never unloads for idleness, but can be evicted.
	Preload bool `yaml:"preload,omitempty" json:"preload,omitempty"`
	// LoadMode overrides the global load_mode (llama-server's -lm); "" follows it.
	LoadMode string `yaml:"load_mode,omitempty" json:"load_mode,omitempty"`

	// GPUID is the legacy single-GPU spelling, folded into GPUIDs on load.
	GPUID *int `yaml:"gpu_id,omitempty" json:"-"`

	// Role is roleReader, roleImageGen, roleSpeech, rolePromptEnhancer,
	// roleDocEmbed or roleDocRerank for the instances image_recognition,
	// image_generation, text_to_speech, prompt_enhancer and docs run; it is
	// never read from a file or the API.
	Role string `yaml:"-" json:"-"`
}

const RoleReader = "image_reader"

// TikaConf points at an Apache Tika server that reads attached documents.
// Without it the browser reads the common formats itself.
type TikaConf struct {
	Enabled bool     `yaml:"enabled" json:"enabled"`
	URL     string   `yaml:"url" json:"url"`
	Timeout Duration `yaml:"timeout,omitempty" json:"timeout,omitempty"`
}

func (t TikaConf) check() error {
	if t.Enabled && t.URL == "" {
		return fmt.Errorf("tika.url is required when tika.enabled is true")
	}
	if t.URL != "" {
		u, err := url.Parse(t.URL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
			return fmt.Errorf("tika.url %q must be an http(s) address like http://127.0.0.1:9998", t.URL)
		}
	}
	if t.Timeout.Duration < 0 {
		return fmt.Errorf("tika.timeout must be >= 0")
	}
	return nil
}

const (
	ReaderName           = "image-reader"
	defaultReaderPort    = 9095
	defaultReaderModel   = "qwen3.5-4b"
	defaultReaderCtx     = 16384
	defaultReaderWait    = 2 * time.Minute
	MaxReaderTextBytes   = 64 << 10
	ReaderMaxTokens      = 2048
	ReaderParallel       = 2
	ReaderMaxInFlight    = 16
	readerMinImageTokens = 256
)

// readerModels are the image readers offered by name, with what Settings
// calls them. Any other model with a vision projector works too: an HF
// repo:quant, or a local .gguf with --mmproj in extra_args. The default is
// the stock Qwen3.5-4B, which the prompt enhancer uses too: it suits a family.
// The Heretic one has its refusals removed (6/100 refusals, KL 0.022 on its
// card), so it describes any image and enhances any prompt: only for whoever
// picks it. Its repo has only an F16 projector, which GPUs without BF16 run
// faster.
var readerModels = map[string]struct{ Ref, Label string }{
	"qwen3.5-4b":         {"unsloth/Qwen3.5-4B-GGUF:Q4_K_M", "Qwen3.5-4B"},
	"qwen3.5-2b":         {"unsloth/Qwen3.5-2B-GGUF:Q4_K_M", "Qwen3.5-2B, faster"},
	"qwen3.5-4b-heretic": {"darrellbest/Qwen3.5-4B-Heretic-GGUF:Q4_K_M", "Qwen3.5-4B Heretic: no refusals, not for children"},
}

// ImageRecConf runs a small vision model as its own instance, image-reader.
// It describes images attached in the chat for models that can't see them.
type ImageRecConf struct {
	Enabled       bool     `yaml:"enabled" json:"enabled"`
	Model         string   `yaml:"model,omitempty" json:"model,omitempty"`
	Port          int      `yaml:"port,omitempty" json:"port,omitempty"`
	GPUIDs        []int    `yaml:"gpu_ids,omitempty" json:"gpu_ids,omitempty"`
	ContextLength int      `yaml:"context_length,omitempty" json:"context_length,omitempty"`
	ExtraArgs     []string `yaml:"extra_args,omitempty" json:"extra_args,omitempty"`
	Timeout       Duration `yaml:"timeout,omitempty" json:"timeout,omitempty"`
}

// Model resolves a preset name (qwen3.5-4b, qwen3.5-2b, qwen3.5-4b-heretic)
// to its HF reference.
func (c ImageRecConf) ModelOrDefault() string {
	m := strings.TrimSpace(c.Model)
	if m == "" {
		m = defaultReaderModel
	}
	if p, ok := readerModels[strings.ToLower(m)]; ok {
		return p.Ref
	}
	return m
}

func (c ImageRecConf) port() int {
	if c.Port > 0 {
		return c.Port
	}
	return defaultReaderPort
}

func (c ImageRecConf) TimeoutOrDefault() time.Duration {
	if c.Timeout.Duration > 0 {
		return c.Timeout.Duration
	}
	return defaultReaderWait
}

// InstanceConf is the image-reader instance. Its extra_args are its own, so
// flags meant for the chat models (a draft model, -np 1) don't reach it.
func (c ImageRecConf) InstanceConf() InstanceConf {
	gpus := append([]int(nil), c.GPUIDs...)
	if len(gpus) == 0 {
		gpus = []int{0}
	}
	ctx := c.ContextLength
	if ctx == 0 {
		ctx = defaultReaderCtx
	}
	jinja := true
	extra := append([]string{}, c.ExtraArgs...)
	if !slices.Contains(extra, "--image-min-tokens") {
		// Below ~256 tokens (a small screenshot, an icon) Qwen3.5 2B invented
		// whole scenes in our tests; normal images use more than that anyway.
		extra = append([]string{"--image-min-tokens", strconv.Itoa(readerMinImageTokens)}, extra...)
	}
	return InstanceConf{Name: ReaderName, Model: c.ModelOrDefault(), Port: c.port(), GPUIDs: gpus, AutoStart: true,
		ContextLength: &ctx, Jinja: &jinja, ExtraArgs: &extra, Role: RoleReader}
}

func (c ImageRecConf) check() error {
	var errs []error
	if c.Port != 0 && !validPort(c.Port) {
		errs = append(errs, fmt.Errorf("image_recognition.port must be 1-65535"))
	}
	if err := ValidateModelRef(c.ModelOrDefault()); err != nil {
		errs = append(errs, fmt.Errorf("image_recognition.model: %w (use qwen3.5-4b, qwen3.5-2b, qwen3.5-4b-heretic or a model with a vision projector)", err))
	}
	for _, id := range c.GPUIDs {
		if id < 0 {
			errs = append(errs, fmt.Errorf("image_recognition.gpu_ids: gpu id %d must be >= 0", id))
		}
	}
	if c.ContextLength < 0 {
		errs = append(errs, fmt.Errorf("image_recognition.context_length must be > 0"))
	}
	if c.Timeout.Duration < 0 {
		errs = append(errs, fmt.Errorf("image_recognition.timeout must be >= 0"))
	}
	return errors.Join(errs...)
}

// clash reports an instance that would collide with the image reader.
func (c ImageRecConf) clash(ic InstanceConf) error {
	if !c.Enabled {
		return nil
	}
	if ic.Name == ReaderName {
		return fmt.Errorf("the name %q belongs to the image reader (Settings, Add-ons, Image reader); pick another name", ReaderName)
	}
	if ic.Port == c.port() {
		return fmt.Errorf("port %d is used by the image reader (Settings, Add-ons, Image reader); pick another port", ic.Port)
	}
	return nil
}

// SupervisorParams is a consistent snapshot of the settings the supervisor and
// health loop act on; they can change at any time via PUT /api/settings.
type supervisorParams struct {
	MaxRestarts    int
	RestartDelay   time.Duration
	HealthInterval time.Duration
	UnhealthyAfter int
}

func (cfg *Config) SupervisorParams() supervisorParams {
	cfg.Mu.RLock()
	defer cfg.Mu.RUnlock()
	return supervisorParams{
		MaxRestarts:    cfg.MaxRestarts,
		RestartDelay:   cfg.RestartDelay.Duration,
		HealthInterval: cfg.HealthCheckInterval.Duration,
		UnhealthyAfter: cfg.UnhealthyAfter,
	}
}

func (cfg *Config) GPUEnvVar() string {
	switch cfg.GPUBackend {
	case "cuda":
		return "CUDA_VISIBLE_DEVICES"
	case "rocm":
		return "HIP_VISIBLE_DEVICES"
	case "rocm_rocr":
		return "ROCR_VISIBLE_DEVICES"
	case "metal":
		return ""
	default:
		return "GGML_VK_VISIBLE_DEVICES"
	}
}

type Duration struct {
	time.Duration
}

func (d *Duration) UnmarshalYAML(value *yaml.Node) error {
	var s string
	if err := value.Decode(&s); err != nil {
		return err
	}
	parsed, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", s, err)
	}
	d.Duration = parsed
	return nil
}

func (d Duration) MarshalYAML() (interface{}, error) {
	return d.Duration.String(), nil
}

func (d Duration) MarshalJSON() ([]byte, error) {
	return []byte(`"` + d.Duration.String() + `"`), nil
}

func (d *Duration) UnmarshalJSON(b []byte) error {
	s := string(b)
	if len(s) < 2 {
		return fmt.Errorf("invalid duration value: %s", s)
	}
	s = s[1 : len(s)-1]
	parsed, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	d.Duration = parsed
	return nil
}

func LoadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading config: %w", err)
	}
	cfg, err := DecodeConfig(data)
	if err != nil {
		return nil, err
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid config %s: %w", path, err)
	}
	cfg.Path = path
	cfg.SetDiskSumLocked(data)
	return cfg, nil
}

func (cfg *Config) SetDiskSumLocked(data []byte) {
	sum := sha256.Sum256(data)
	cfg.diskSum = &sum
}

// ErrConfigChangedOnDisk is returned by saves when config.yaml was edited by
// hand after it was loaded; saving would silently revert that edit.
var ErrConfigChangedOnDisk = errors.New("config.yaml was changed on disk after AI Hub loaded it; restart AI Hub to pick up the edit (this change was not saved, so your edit is kept)")

// writeConfigLocked writes data as the new config file unless the file was
// changed on disk since it was loaded or last written by us.
func (cfg *Config) writeConfigLocked(data []byte) error {
	if cfg.diskSum != nil {
		current, err := os.ReadFile(cfg.Path)
		switch {
		case err == nil && sha256.Sum256(current) != *cfg.diskSum:
			return ErrConfigChangedOnDisk
		case err != nil && !os.IsNotExist(err):
			return fmt.Errorf("reading config before save: %w", err)
		}
	}
	if err := WriteFileAtomic(cfg.Path, data); err != nil {
		return err
	}
	cfg.SetDiskSumLocked(data)
	return nil
}

// DecodeConfig parses YAML on top of the built-in defaults. It does not
// Validate; callers decide what to check first.
func DecodeConfig(data []byte) (*Config, error) {
	cfg := &Config{
		ManagerPort:         8080,
		RestartDelay:        Duration{5 * time.Second},
		MaxRestarts:         10,
		HealthCheckInterval: Duration{30 * time.Second},
		HealthCheckTimeout:  Duration{5 * time.Second},
		UnhealthyAfter:      3,
		GPUBackend:          "vulkan",
		Host:                "127.0.0.1", // models are reached through AI Hub, with its accounts and keys
		NGL:                 99,
		MainGPU:             0,
		ContextLength:       16384,
		CacheTypeK:          "q8_0",
		CacheTypeV:          "q8_0",
		Jinja:               true,
		VRAMMarginMB:        DefaultVRAMMarginMB,
		OnDemand:            DefaultOnDemand(),
		RAMCache:            RAMCacheConf{ReserveGB: defaultRAMReserveGB},
		WebTools:            WebToolsConf{Fetch: WebFetchConf{Enabled: true}}, // Read pages
	}
	// Strict: a typo'd key (gpu_backed: rocm) must fail loudly instead of
	// silently leaving a default in place.
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(cfg); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("parsing config: %w", err)
	}
	for i := range cfg.Instances {
		ic := &cfg.Instances[i]
		if len(ic.GPUIDs) == 0 && ic.GPUID != nil {
			ic.GPUIDs = []int{*ic.GPUID}
		}
		ic.GPUID = nil
	}
	if k, err := CleanAPIKeys(cfg.APIKeys); err == nil {
		cfg.APIKeys = k
	}
	if o, err := cleanCORSOrigins(cfg.CORSOrigins); err == nil {
		cfg.CORSOrigins = o
	}
	return cfg, nil
}

var validBackends = map[string]bool{"vulkan": true, "cuda": true, "rocm": true, "rocm_rocr": true, "metal": true}

// Validate checks a whole config with the same rules the API applies to single
// changes, so a hand-edited or imported file can't produce a state the API
// would refuse, or one that breaks the supervisor (a zero health interval used
// to panic it).
func (cfg *Config) Validate() error {
	var errs []error
	check := func(ok bool, format string, args ...any) {
		if !ok {
			errs = append(errs, fmt.Errorf(format, args...))
		}
	}
	check(cfg.ServerBin != "", "server_bin is required")
	check(validPort(cfg.ManagerPort), "manager_port must be 1-65535")
	check(cfg.RestartDelay.Duration > 0, "restart_delay must be > 0")
	check(cfg.HealthCheckInterval.Duration > 0, "health_check_interval must be > 0")
	check(cfg.HealthCheckTimeout.Duration >= 0, "health_check_timeout must be >= 0")
	check(cfg.MaxRestarts >= 0, "max_restarts must be >= 0")
	check(cfg.UnhealthyAfter >= 0, "unhealthy_after must be >= 0")
	check(cfg.NGL >= 0, "ngl must be >= 0")
	check(cfg.MainGPU >= 0, "main_gpu must be >= 0")
	check(cfg.ContextLength > 0, "context_length must be > 0")
	check(validVRAMMargin(cfg.VRAMMarginMB), "vram_margin_mb must be 0-%d", maxVRAMMarginMB)
	check(validBackends[cfg.GPUBackend], "gpu_backend %q must be one of: vulkan, cuda, rocm, rocm_rocr, metal", cfg.GPUBackend)
	check(validHost(cfg.Host), "host %q must be an IP address or a host name (127.0.0.1 keeps the models on this machine)", cfg.Host)
	if err := cfg.Tika.check(); err != nil {
		errs = append(errs, err)
	}
	if err := cfg.WebTools.Check(); err != nil {
		errs = append(errs, err)
	}
	if err := cfg.Crawler.Check(); err != nil {
		errs = append(errs, err)
	}
	if err := cfg.Cloud.Check(); err != nil {
		errs = append(errs, err)
	}
	if _, err := cfg.Chat.clean(); err != nil {
		errs = append(errs, err)
	}
	if _, err := CleanAPIKeys(cfg.APIKeys); err != nil {
		errs = append(errs, err)
	}
	if _, err := cleanCORSOrigins(cfg.CORSOrigins); err != nil {
		errs = append(errs, err)
	}
	check(cfg.DefaultModel == "" || validateInstanceName(cfg.DefaultModel) == nil, "default_model %q is not an instance name", cfg.DefaultModel)
	if err := cfg.ImageRecognition.check(); err != nil {
		errs = append(errs, err)
	}
	if r := cfg.ImageRecognition; r.Enabled {
		check(r.port() != cfg.ManagerPort, "image_recognition.port %d is AI Hub's own port", r.port())
	}
	if err := cfg.ImageGeneration.Check(); err != nil {
		errs = append(errs, err)
	}
	if g := cfg.ImageGeneration; g.Enabled {
		r := cfg.ImageRecognition
		for _, e := range g.Entries() {
			check(e.Port != cfg.ManagerPort, "image model %s: port %d is AI Hub's own port", e.Name, e.Port)
			check(!r.Enabled || e.Port != r.port(), "image model %s: port %d is the image reader's port", e.Name, e.Port)
			check(!r.Enabled || e.Name != ReaderName, "image model %s: the name belongs to the image reader", e.Name)
			check(len(e.GPUIDs) < 2 || cfg.GPUBackend != "metal", "image model %s: two GPUs need gpu_backend rocm, vulkan or cuda", e.Name)
		}
	}
	if err := cfg.TextToSpeech.check(); err != nil {
		errs = append(errs, err)
	}
	if err := cfg.PromptEnhancer.check(); err != nil {
		errs = append(errs, err)
	}
	errs = append(errs, cfg.PromptEnhancer.checkAgainst(cfg)...)
	if err := cfg.PublicAPI.check(); err != nil {
		errs = append(errs, err)
	}
	if err := cfg.OnDemand.check(); err != nil {
		errs = append(errs, err)
	}
	if !validLoadMode(cfg.LoadMode) {
		errs = append(errs, loadModeErr("load_mode", cfg.LoadMode))
	}
	errs = append(errs, cfg.checkArgs()...)
	if err := cfg.RAMCache.check(); err != nil {
		errs = append(errs, err)
	}
	if err := cfg.Backup.check(); err != nil {
		errs = append(errs, err)
	}
	if err := cfg.MCP.check(); err != nil {
		errs = append(errs, err)
	}
	if err := cfg.Docs.Check(); err != nil {
		errs = append(errs, err)
	}
	errs = append(errs, cfg.Docs.checkAgainst(cfg)...)
	if s := cfg.TextToSpeech; s.Enabled {
		r, g := cfg.ImageRecognition, cfg.ImageGeneration
		for _, e := range s.Entries() {
			check(e.Port != cfg.ManagerPort, "voice model %s: port %d is AI Hub's own port", e.Name, e.Port)
			check(!r.Enabled || e.Port != r.port(), "voice model %s: port %d is the image reader's port", e.Name, e.Port)
			check(!r.Enabled || e.Name != ReaderName, "voice model %s: the name belongs to the image reader", e.Name)
			if g.Enabled {
				for _, ie := range g.Entries() {
					check(e.Port != ie.Port, "voice model %s: port %d is image model %s's port", e.Name, e.Port, ie.Name)
					check(e.Name != ie.Name, "voice model %s: the name belongs to an image model", e.Name)
				}
			}
		}
	}

	names := map[string]bool{}
	ports := map[int]bool{}
	for i, ic := range cfg.Instances {
		if err := ValidateInstance(ic); err != nil {
			errs = append(errs, fmt.Errorf("instances[%d] (%s): %w", i, ic.Name, err))
			continue
		}
		check(!names[ic.Name], "duplicate instance name: %q", ic.Name)
		check(!ports[ic.Port], "duplicate port: %d", ic.Port)
		check(ic.Port != cfg.ManagerPort, "instance %q uses AI Hub's own port %d", ic.Name, ic.Port)
		if err := cfg.ImageRecognition.clash(ic); err != nil {
			errs = append(errs, err)
		}
		if err := cfg.ImageGeneration.clash(ic); err != nil {
			errs = append(errs, err)
		}
		if err := cfg.TextToSpeech.clash(ic); err != nil {
			errs = append(errs, err)
		}
		if err := cfg.PromptEnhancer.clash(ic); err != nil {
			errs = append(errs, err)
		}
		if err := cfg.Docs.clash(ic); err != nil {
			errs = append(errs, err)
		}
		names[ic.Name] = true
		ports[ic.Port] = true
	}
	return errors.Join(errs...)
}

// ApplyLocked replaces every persisted setting with n's, so a later save
// writes what was imported instead of the stale in-memory copy. The file's
// fields are copied by reflection so a field added to Config later can't be
// forgotten here; Mu and Path (yaml:"-") are this Config's own. cfg.Mu must
// be held for writing.
func (cfg *Config) ApplyLocked(n *Config) {
	dst := reflect.ValueOf(cfg).Elem()
	src := reflect.ValueOf(n).Elem()
	for i := 0; i < dst.NumField(); i++ {
		if f := dst.Type().Field(i); f.IsExported() && f.Tag.Get("yaml") != "-" {
			dst.Field(i).Set(src.Field(i))
		}
	}
}

// instanceNameRe keeps names safe in URL paths and HTML: letters, digits,
// space, dot, underscore and dash, starting with a letter or digit.
var instanceNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._-]{0,63}$`)

func validateInstanceName(name string) error {
	if !instanceNameRe.MatchString(name) || strings.TrimSpace(name) != name {
		return fmt.Errorf("invalid instance name %q: use letters, digits, space, . _ - (max 64)", name)
	}
	if name == "all" {
		return fmt.Errorf(`instance name "all" is reserved`)
	}
	return nil
}

// validateLabel allows any text a person would call a model by, up to 64
// characters, without line breaks or other control characters (the page
// escapes it).
func validateLabel(l string) error {
	if l == "" {
		return nil
	}
	if !utf8.ValidString(l) || utf8.RuneCountInString(l) > 64 || strings.TrimSpace(l) != l ||
		strings.ContainsFunc(l, func(r rune) bool { return r < ' ' || r == 0x7f }) {
		return fmt.Errorf("invalid label %q: up to 64 characters on one line, without spaces at the ends", l)
	}
	return nil
}

func validPort(p int) bool { return p >= 1 && p <= 65535 }

// cleanCORSOrigins checks each entry is "*" or an origin like
// http://app.lan:3000 (scheme and host, no path), lower-cased.
func cleanCORSOrigins(in []string) ([]string, error) {
	var out []string
	for _, o := range in {
		o = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(o), "/"))
		if o == "" {
			continue
		}
		if o != "*" {
			u, err := url.Parse(o)
			if err != nil || u.Scheme == "" || u.Host == "" || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
				return nil, fmt.Errorf("cors_origins: %q must be \"*\" or an origin like http://app.lan:3000", o)
			}
		}
		if !slices.Contains(out, o) {
			out = append(out, o)
		}
	}
	return out, nil
}

// ValidateInstance checks one instance on its own; uniqueness across instances
// is the caller's job.
func ValidateInstance(ic InstanceConf) error {
	switch {
	case ic.Name == "":
		return fmt.Errorf("name is required")
	case validateInstanceName(ic.Name) != nil:
		return validateInstanceName(ic.Name)
	case validateLabel(ic.Label) != nil:
		return validateLabel(ic.Label)
	case ic.Model == "":
		return fmt.Errorf("model is required")
	case ValidateModelRef(ic.Model) != nil:
		return ValidateModelRef(ic.Model)
	case !validPort(ic.Port):
		return fmt.Errorf("port must be 1-65535")
	case len(ic.GPUIDs) == 0:
		return fmt.Errorf("gpu_ids must contain at least one GPU ID")
	}
	for _, id := range ic.GPUIDs {
		if id < 0 {
			return fmt.Errorf("gpu id %d must be >= 0", id)
		}
	}
	if ic.NGL != nil && *ic.NGL < 0 {
		return fmt.Errorf("ngl must be >= 0")
	}
	if ic.ContextLength != nil && *ic.ContextLength <= 0 {
		return fmt.Errorf("context_length must be > 0")
	}
	switch ic.Load {
	case "", LoadAlways, LoadOnDemand, LoadManual:
	default:
		return fmt.Errorf("load %q must be always, on_demand or manual", ic.Load)
	}
	if ic.IdleUnload != nil && ic.IdleUnload.Duration < 0 {
		return fmt.Errorf("idle_unload must be >= 0 (0 = never)")
	}
	if ic.Preload && ic.Load != LoadOnDemand {
		return fmt.Errorf("preload (a home model) needs load: on_demand")
	}
	if !validLoadMode(ic.LoadMode) {
		return loadModeErr("load_mode", ic.LoadMode)
	}
	if ic.ExtraArgs != nil {
		return CheckExtraArgs("extra_args", *ic.ExtraArgs)
	}
	return nil
}

type Settings struct {
	ServerBin           string    `json:"server_bin"`
	ManagerPort         int       `json:"manager_port"`
	RestartDelay        string    `json:"restart_delay"`
	MaxRestarts         *int      `json:"max_restarts,omitempty"`
	HealthCheckInterval string    `json:"health_check_interval"`
	GPUBackend          string    `json:"gpu_backend"`
	Host                string    `json:"host"`
	NGL                 *int      `json:"ngl,omitempty"`
	MainGPU             *int      `json:"main_gpu,omitempty"`
	ContextLength       *int      `json:"context_length,omitempty"`
	CacheTypeK          string    `json:"cache_type_k"`
	CacheTypeV          string    `json:"cache_type_v"`
	Jinja               *bool     `json:"jinja,omitempty"`
	ExtraArgs           *[]string `json:"extra_args,omitempty"`
	// ExtraArgsLine is ExtraArgs as one shell-quoted line, for the UI's text
	// field. When sent it takes precedence over ExtraArgs.
	ExtraArgsLine *string `json:"extra_args_line,omitempty"`
	// APIKeys and DefaultModel are the /v1 API's; CORSOrigins is reported
	// here but changed in the network section.
	APIKeys      *[]APIKey `json:"api_keys,omitempty"`
	DefaultModel *string   `json:"default_model,omitempty"`
	CORSOrigins  []string  `json:"cors_origins"`
	// APIUsage is each key's usage, in api_keys order. It is only reported.
	APIUsage []KeyUsage `json:"api_usage,omitempty"`
	// Chat is the general chat settings; when sent it replaces them whole.
	Chat *ChatConf `json:"chat,omitempty"`
	// VRAMMarginMB is kept free on every GPU by the fit check.
	VRAMMarginMB *int `json:"vram_margin_mb,omitempty"`
	// OnDemand is load on request; only the fields sent change.
	OnDemand *OnDemandSettings `json:"on_demand,omitempty"`
	// LoadMode is llama-server's -lm for every instance (default = no flag).
	LoadMode *string `json:"load_mode,omitempty"`
	// RAMCache keeps on-request models' files in RAM; when sent it replaces
	// the section whole.
	RAMCache *RAMCacheConf `json:"ram_cache,omitempty"`
	// Updates is the daily check for a new version; when sent it replaces
	// the section whole.
	Updates *UpdatesConf `json:"updates,omitempty"`
	// Backup is the nightly backup; when sent it replaces the section whole.
	// A new folder asks for the admin's password.
	Backup *BackupConf `json:"backup,omitempty"`
}

func (cfg *Config) GetSettings() Settings {
	cfg.Mu.RLock()
	defer cfg.Mu.RUnlock()
	jinja := cfg.Jinja
	extra := append([]string(nil), cfg.ExtraArgs...)
	line := JoinArgs(extra)
	maxRestarts, ngl, mainGPU, ctxLen, margin := cfg.MaxRestarts, cfg.NGL, cfg.MainGPU, cfg.ContextLength, cfg.VRAMMarginMB
	keys := maskedKeys(cfg.APIKeys)
	origins := append([]string{}, cfg.CORSOrigins...)
	defModel := cfg.DefaultModel
	chat := cfg.Chat
	od := cfg.OnDemand.settings()
	loadMode := cfg.LoadMode
	if loadMode == "" {
		loadMode = LoadModeDefault
	}
	ram := cfg.RAMCache
	updates := cfg.Updates
	bk := cfg.Backup
	return Settings{
		ServerBin:           cfg.ServerBin,
		ManagerPort:         cfg.ManagerPort,
		RestartDelay:        cfg.RestartDelay.Duration.String(),
		MaxRestarts:         &maxRestarts,
		HealthCheckInterval: cfg.HealthCheckInterval.Duration.String(),
		GPUBackend:          cfg.GPUBackend,
		Host:                cfg.Host,
		NGL:                 &ngl,
		MainGPU:             &mainGPU,
		ContextLength:       &ctxLen,
		CacheTypeK:          cfg.CacheTypeK,
		CacheTypeV:          cfg.CacheTypeV,
		Jinja:               &jinja,
		ExtraArgs:           &extra,
		ExtraArgsLine:       &line,
		APIKeys:             &keys,
		DefaultModel:        &defModel,
		CORSOrigins:         origins,
		Chat:                &chat,
		VRAMMarginMB:        &margin,
		OnDemand:            &od,
		LoadMode:            &loadMode,
		RAMCache:            &ram,
		Updates:             &updates,
		Backup:              &bk,
	}
}

// ChatDefaults is the general chat settings. The pointers in it are never
// written through (an update replaces the whole struct), so sharing is safe.
func (cfg *Config) ChatDefaults() ChatConf {
	cfg.Mu.RLock()
	defer cfg.Mu.RUnlock()
	return cfg.Chat
}

// UpdateSettings saves the fields s sets. Like SetSection, a sensitive change
// (other extra arguments, a host off this machine, a new API key) is made
// only when confirmed (the caller checked the admin's password); otherwise it
// returns the reason with ErrConfirmNeeded and changes nothing.
func (cfg *Config) UpdateSettings(s Settings, confirmed bool) (reason string, err error) {
	if s.ExtraArgsLine != nil {
		args, err := splitArgs(*s.ExtraArgsLine)
		if err != nil {
			return "", fmt.Errorf("invalid extra_args: %w", err)
		}
		s.ExtraArgs = &args
	}

	cfg.Mu.Lock()
	defer cfg.Mu.Unlock()

	// Numeric fields are optional: a client changing one setting must not reset
	// the others (an omitted max_restarts used to become 0 = unlimited).
	if s.MaxRestarts != nil && *s.MaxRestarts < 0 {
		return "", fmt.Errorf("max_restarts must be >= 0")
	}
	if s.NGL != nil && *s.NGL < 0 {
		return "", fmt.Errorf("ngl must be >= 0")
	}
	if s.MainGPU != nil && *s.MainGPU < 0 {
		return "", fmt.Errorf("main_gpu must be >= 0")
	}
	if s.ContextLength != nil && *s.ContextLength <= 0 {
		return "", fmt.Errorf("context_length must be > 0")
	}
	if s.VRAMMarginMB != nil && !validVRAMMargin(*s.VRAMMarginMB) {
		return "", fmt.Errorf("vram_margin_mb must be 0-%d", maxVRAMMarginMB)
	}
	if s.GPUBackend != "" && !validBackends[s.GPUBackend] {
		return "", fmt.Errorf("gpu_backend must be one of: vulkan, cuda, rocm, rocm_rocr, metal")
	}
	if s.Host != "" && !validHost(s.Host) {
		return "", fmt.Errorf("host %q must be an IP address or a host name (127.0.0.1 keeps the models on this machine)", s.Host)
	}
	reason = hostChange(cfg.Host, s.Host)
	if s.LoadMode != nil && !validLoadMode(*s.LoadMode) {
		return "", loadModeErr("load_mode", *s.LoadMode)
	}
	if s.RAMCache != nil {
		if err := s.RAMCache.check(); err != nil {
			return "", err
		}
	}
	if s.Backup != nil {
		if err := s.Backup.check(); err != nil {
			return "", err
		}
		reason = firstReason(reason, backupDirChange(cfg.Backup, *s.Backup))
	}
	if s.ExtraArgs != nil {
		if err := CheckRemovedFlags("extra_args", *s.ExtraArgs); err != nil {
			return "", err
		}
		if err := CheckExtraArgs("extra_args", *s.ExtraArgs); err != nil {
			return "", err
		}
		if !slices.Equal(*s.ExtraArgs, cfg.ExtraArgs) {
			reason = firstReason(reason, whyArgs)
		}
	}

	if s.ServerBin != "" && s.ServerBin != cfg.ServerBin {
		return "", fmt.Errorf("server_bin isn't changed here: change the llama-server program in Settings, System (with Advanced on), which asks for your password")
	}
	if s.CORSOrigins != nil {
		if o, err := cleanCORSOrigins(s.CORSOrigins); err != nil || !slices.Equal(o, cfg.CORSOrigins) {
			return "", fmt.Errorf("cors_origins isn't changed here: change it in Settings, Network and internet, which asks for your password")
		}
	}
	var keys []APIKey
	if s.APIKeys != nil {
		restored, added, err := restoreKeys(cfg.APIKeys, *s.APIKeys)
		if err != nil {
			return "", err
		}
		if keys, err = CleanAPIKeys(restored); err != nil {
			return "", err
		}
		if added {
			reason = firstReason(reason, whyKey)
		}
	}
	var defModel string
	if s.DefaultModel != nil {
		defModel = strings.TrimSpace(*s.DefaultModel)
		if defModel != "" && !slices.ContainsFunc(cfg.ManagedInstancesLocked(), func(ic InstanceConf) bool { return ic.Name == defModel }) {
			return "", fmt.Errorf("default_model: there is no instance %q", defModel)
		}
	}
	var chat ChatConf
	if s.Chat != nil {
		c, err := s.Chat.clean()
		if err != nil {
			return "", err
		}
		chat = c
	}
	onDemand := cfg.OnDemand
	if s.OnDemand != nil {
		od, err := cfg.OnDemand.apply(*s.OnDemand)
		if err != nil {
			return "", err
		}
		onDemand = od
	}
	// Parse everything before assigning anything, so a rejected update leaves
	// the live config untouched.
	restartDelay, err := parsePositiveDuration("restart_delay", s.RestartDelay)
	if err != nil {
		return "", err
	}
	healthInterval, err := parsePositiveDuration("health_check_interval", s.HealthCheckInterval)
	if err != nil {
		return "", err
	}

	if reason != "" && !confirmed {
		return reason, ErrConfirmNeeded
	}

	prev := cfg.snapshotLocked()
	if restartDelay > 0 {
		cfg.RestartDelay = Duration{restartDelay}
	}
	if healthInterval > 0 {
		cfg.HealthCheckInterval = Duration{healthInterval}
	}
	if s.MaxRestarts != nil {
		cfg.MaxRestarts = *s.MaxRestarts
	}
	if s.GPUBackend != "" {
		cfg.GPUBackend = s.GPUBackend
	}
	if s.Host != "" {
		cfg.Host = s.Host
	}
	if s.NGL != nil {
		cfg.NGL = *s.NGL
	}
	if s.MainGPU != nil {
		cfg.MainGPU = *s.MainGPU
	}
	if s.ContextLength != nil {
		cfg.ContextLength = *s.ContextLength
	}
	if s.CacheTypeK != "" {
		cfg.CacheTypeK = s.CacheTypeK
	}
	if s.CacheTypeV != "" {
		cfg.CacheTypeV = s.CacheTypeV
	}
	if s.Jinja != nil {
		cfg.Jinja = *s.Jinja
	}
	if s.ExtraArgs != nil {
		cfg.ExtraArgs = append([]string(nil), (*s.ExtraArgs)...)
	}
	if s.APIKeys != nil {
		cfg.APIKeys = keys
	}
	if s.DefaultModel != nil {
		cfg.DefaultModel = defModel
	}
	if s.Chat != nil {
		cfg.Chat = chat
	}
	if s.VRAMMarginMB != nil {
		cfg.VRAMMarginMB = *s.VRAMMarginMB
	}
	cfg.OnDemand = onDemand
	if s.LoadMode != nil {
		cfg.LoadMode = *s.LoadMode
		if cfg.LoadMode == LoadModeDefault {
			cfg.LoadMode = ""
		}
	}
	if s.RAMCache != nil {
		cfg.RAMCache = *s.RAMCache
	}
	if s.Updates != nil {
		cfg.Updates = *s.Updates
	}
	if s.Backup != nil {
		cfg.Backup = *s.Backup
	}

	return reason, cfg.saveOrRollbackLocked(prev)
}

// parsePositiveDuration parses an optional duration setting; "" means unset
// and returns 0.
func parsePositiveDuration(name, v string) (time.Duration, error) {
	if v == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("invalid %s: %w", name, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("%s must be > 0", name)
	}
	return d, nil
}

func (cfg *Config) GetInstances() []InstanceConf {
	cfg.Mu.RLock()
	defer cfg.Mu.RUnlock()
	out := make([]InstanceConf, len(cfg.Instances))
	copy(out, cfg.Instances)
	return out
}

func (cfg *Config) CheckInstanceLocked(ic InstanceConf) error {
	if err := ValidateInstance(ic); err != nil {
		return err
	}
	if ic.Port == cfg.ManagerPort {
		return fmt.Errorf("port %d is AI Hub's own port", ic.Port)
	}
	if err := cfg.ImageRecognition.clash(ic); err != nil {
		return err
	}
	if err := cfg.ImageGeneration.clash(ic); err != nil {
		return err
	}
	if err := cfg.TextToSpeech.clash(ic); err != nil {
		return err
	}
	if err := cfg.PromptEnhancer.clash(ic); err != nil {
		return err
	}
	return cfg.Docs.clash(ic)
}

// ManagedInstancesLocked is every instance the manager runs: the configured
// ones, then the image reader, the prompt enhancer, the image models, the
// voice models and the Docs models when they are enabled.
func (cfg *Config) ManagedInstancesLocked() []InstanceConf {
	out := append([]InstanceConf(nil), cfg.Instances...)
	if cfg.ImageRecognition.Enabled {
		out = append(out, cfg.ImageRecognition.InstanceConf())
	}
	if cfg.PromptEnhancer.ownInstance() {
		out = append(out, cfg.PromptEnhancer.InstanceConf())
	}
	if cfg.ImageGeneration.Enabled {
		for _, e := range cfg.ImageGeneration.Entries() {
			out = append(out, e.InstanceConf())
		}
	}
	if cfg.TextToSpeech.Enabled {
		for _, e := range cfg.TextToSpeech.Entries() {
			out = append(out, e.InstanceConf())
		}
	}
	for _, e := range cfg.Docs.Models() {
		out = append(out, e.InstanceConf())
	}
	return out
}

func (cfg *Config) AddInstance(ic InstanceConf) error {
	cfg.Mu.Lock()
	defer cfg.Mu.Unlock()
	if err := cfg.CheckInstanceLocked(ic); err != nil {
		return err
	}
	for _, existing := range cfg.Instances {
		if existing.Name == ic.Name {
			return fmt.Errorf("duplicate instance name: %q", ic.Name)
		}
		if existing.Port == ic.Port {
			return fmt.Errorf("duplicate port: %d", ic.Port)
		}
	}
	prev := cfg.snapshotLocked()
	cfg.Instances = append(cfg.Instances, ic)
	return cfg.saveOrRollbackLocked(prev)
}

func (cfg *Config) UpdateInstance(name string, ic InstanceConf) error {
	cfg.Mu.Lock()
	defer cfg.Mu.Unlock()
	if err := cfg.CheckInstanceLocked(ic); err != nil {
		return err
	}
	for i, existing := range cfg.Instances {
		if existing.Name == name {
			for j, other := range cfg.Instances {
				if i != j && other.Port == ic.Port {
					return fmt.Errorf("duplicate port: %d", ic.Port)
				}
				if i != j && other.Name == ic.Name {
					return fmt.Errorf("duplicate instance name: %q", ic.Name)
				}
			}
			prev := cfg.snapshotLocked()
			cfg.Instances[i] = ic
			return cfg.saveOrRollbackLocked(prev)
		}
	}
	return fmt.Errorf("instance %q not found", name)
}

func (cfg *Config) DeleteInstance(name string) error {
	cfg.Mu.Lock()
	defer cfg.Mu.Unlock()
	for i, existing := range cfg.Instances {
		if existing.Name == name {
			prev := cfg.snapshotLocked()
			cfg.Instances = append(cfg.Instances[:i], cfg.Instances[i+1:]...)
			return cfg.saveOrRollbackLocked(prev)
		}
	}
	return fmt.Errorf("instance %q not found", name)
}

// snapshotLocked copies every persisted field, including the slices (which
// mutations like DeleteInstance edit in place), so a failed save can be undone.
func (cfg *Config) snapshotLocked() *Config {
	s := &Config{}
	s.ApplyLocked(cfg)
	s.Instances = append([]InstanceConf(nil), cfg.Instances...)
	s.ExtraArgs = append([]string(nil), cfg.ExtraArgs...)
	s.ModelDirs = append([]string(nil), cfg.ModelDirs...)
	s.AllowedHosts = append([]string(nil), cfg.AllowedHosts...)
	s.APIKeys = append([]APIKey(nil), cfg.APIKeys...)
	s.CORSOrigins = append([]string(nil), cfg.CORSOrigins...)
	return s
}

// saveOrRollbackLocked persists the config, restoring prev in memory if the
// write fails, so memory never claims a change the file doesn't have.
func (cfg *Config) saveOrRollbackLocked(prev *Config) error {
	if err := cfg.saveLocked(); err != nil {
		cfg.ApplyLocked(prev)
		return err
	}
	return nil
}

func (cfg *Config) saveLocked() error {
	if cfg.Path == "" {
		return nil
	}
	data, err := yaml.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("marshaling config: %w", err)
	}
	return cfg.writeConfigLocked(data)
}

// WriteFileAtomic replaces path with data so that a crash or a full disk
// mid-write leaves either the old file or the new one, never a truncated mix:
// write a temp file in the same directory, fsync it, then rename it over the
// original. The existing file's permissions are kept, and a symlinked config is
// updated through the link.
func WriteFileAtomic(path string, data []byte) error {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		path = resolved
	}
	mode := os.FileMode(0o640)
	if fi, err := os.Stat(path); err == nil {
		mode = fi.Mode().Perm()
	}
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("writing config: %w", err)
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err := f.Write(data); err != nil {
		f.Close()
		return fmt.Errorf("writing config: %w", err)
	}
	if err := f.Chmod(mode); err != nil {
		f.Close()
		return fmt.Errorf("writing config: %w", err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return fmt.Errorf("writing config: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("writing config: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("writing config: %w", err)
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		d.Close()
	}
	return nil
}

const DefaultVRAMMarginMB = 1024

const maxVRAMMarginMB = 8192

func validVRAMMargin(mb int) bool { return mb >= 0 && mb <= maxVRAMMarginMB }
