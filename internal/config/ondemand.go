package config

import (
	"fmt"
	"time"
)

const (
	LoadAlways   = "always"
	LoadOnDemand = "on_demand"
	LoadManual   = "manual"
)

const (
	defaultIdleUnload  = 30 * time.Minute
	defaultLoadTimeout = 10 * time.Minute
	defaultKeepMin     = time.Minute
	defaultMaxWaiting  = 64
	// defaultWarmEvictAfter: a warm-up may only unload models idle this long.
	defaultWarmEvictAfter = 5 * time.Minute
	// defaultBatchWindow: how long a model about to be unloaded still takes
	// the requests that were waiting for it before the swap.
	defaultBatchWindow = 20 * time.Second
	// defaultPreloadAfter: a home model reloads once its GPUs have been free
	// of other on-request work this long.
	defaultPreloadAfter = 5 * time.Minute
	minLoadTimeout      = 10 * time.Second
	maxLoadTimeout      = time.Hour
	maxMaxWaiting       = 10000
)

// OnDemandConf is the on_demand section, set in Settings.
type OnDemandConf struct {
	// Enabled is the master switch; off, on-request models are manual ones.
	Enabled bool `yaml:"enabled" json:"enabled"`
	// IdleUnload is how long an on-request model may sit idle before it is
	// unloaded; 0 = never. An instance's idle_unload overrides it.
	IdleUnload Duration `yaml:"idle_unload" json:"idle_unload"`
	// LoadTimeout is the longest a request waits for its model, making room
	// included.
	LoadTimeout Duration `yaml:"load_timeout" json:"load_timeout"`
	// KeepMin is how long a model stays loaded before another one may evict
	// it, so two models can't keep swapping each other out.
	KeepMin Duration `yaml:"keep_min" json:"keep_min"`
	// MaxWaiting is how many requests may wait for one model; more are refused.
	MaxWaiting int `yaml:"max_waiting" json:"max_waiting"`
	// WarmEvictAfter: a warm-up (a sleeping model picked in the chat) loads
	// only if it fits without unloading a busy model or one used within this.
	WarmEvictAfter Duration `yaml:"warm_evict_after" json:"warm_evict_after"`
	// BatchWindow: a busy model a load waits for still takes the requests
	// that were already waiting for it, for at most this long.
	BatchWindow Duration `yaml:"batch_window" json:"batch_window"`
	// PreloadAfter: a home model (preload) loads again once its GPUs have
	// been free of other on-request work this long.
	PreloadAfter Duration `yaml:"preload_after" json:"preload_after"`
}

func DefaultOnDemand() OnDemandConf {
	return OnDemandConf{IdleUnload: Duration{defaultIdleUnload}, LoadTimeout: Duration{defaultLoadTimeout},
		KeepMin: Duration{defaultKeepMin}, MaxWaiting: defaultMaxWaiting, WarmEvictAfter: Duration{defaultWarmEvictAfter},
		BatchWindow: Duration{defaultBatchWindow}, PreloadAfter: Duration{defaultPreloadAfter}}
}

// check validates the section. A zero load_timeout or max_waiting (a config
// built in code) means the default.
func (c OnDemandConf) check() error {
	switch {
	case c.IdleUnload.Duration < 0:
		return fmt.Errorf("on_demand.idle_unload must be >= 0 (0 = never)")
	case c.KeepMin.Duration < 0:
		return fmt.Errorf("on_demand.keep_min must be >= 0")
	case c.LoadTimeout.Duration != 0 && (c.LoadTimeout.Duration < minLoadTimeout || c.LoadTimeout.Duration > maxLoadTimeout):
		return fmt.Errorf("on_demand.load_timeout must be between %s and %s", minLoadTimeout, maxLoadTimeout)
	case c.MaxWaiting < 0 || c.MaxWaiting > maxMaxWaiting:
		return fmt.Errorf("on_demand.max_waiting must be 1-%d", maxMaxWaiting)
	case c.WarmEvictAfter.Duration < 0:
		return fmt.Errorf("on_demand.warm_evict_after must be >= 0")
	case c.BatchWindow.Duration < 0 || c.BatchWindow.Duration > maxLoadTimeout:
		return fmt.Errorf("on_demand.batch_window must be between 0 and %s", maxLoadTimeout)
	case c.PreloadAfter.Duration < 0:
		return fmt.Errorf("on_demand.preload_after must be >= 0")
	}
	return nil
}

// OnDemandSettings is the on_demand section in the settings API: durations
// as text like the other settings, and a PUT changes only what it sends.
type OnDemandSettings struct {
	Enabled     *bool   `json:"enabled,omitempty"`
	IdleUnload  *string `json:"idle_unload,omitempty"`
	LoadTimeout *string `json:"load_timeout,omitempty"`
	KeepMin     *string `json:"keep_min,omitempty"`
	MaxWaiting  *int    `json:"max_waiting,omitempty"`
	// Phase 6: warm-ups, batching before a swap, home models.
	WarmEvictAfter *string `json:"warm_evict_after,omitempty"`
	BatchWindow    *string `json:"batch_window,omitempty"`
	PreloadAfter   *string `json:"preload_after,omitempty"`
}

func (c OnDemandConf) settings() OnDemandSettings {
	en, idle, timeout, keep, max := c.Enabled, c.IdleUnload.Duration.String(), c.LoadTimeout.Duration.String(), c.KeepMin.Duration.String(), c.MaxWaiting
	warm, batch, pre := c.WarmEvictAfter.Duration.String(), c.BatchWindow.Duration.String(), c.PreloadAfter.Duration.String()
	return OnDemandSettings{Enabled: &en, IdleUnload: &idle, LoadTimeout: &timeout, KeepMin: &keep, MaxWaiting: &max,
		WarmEvictAfter: &warm, BatchWindow: &batch, PreloadAfter: &pre}
}

// apply returns c with what s sends, checked.
func (c OnDemandConf) apply(s OnDemandSettings) (OnDemandConf, error) {
	dur := func(name string, v *string, dst *Duration) error {
		if v == nil {
			return nil
		}
		d, err := time.ParseDuration(*v)
		if err != nil {
			return fmt.Errorf("invalid on_demand.%s: %w", name, err)
		}
		dst.Duration = d
		return nil
	}
	if s.Enabled != nil {
		c.Enabled = *s.Enabled
	}
	if err := dur("idle_unload", s.IdleUnload, &c.IdleUnload); err != nil {
		return c, err
	}
	if err := dur("load_timeout", s.LoadTimeout, &c.LoadTimeout); err != nil {
		return c, err
	}
	if err := dur("keep_min", s.KeepMin, &c.KeepMin); err != nil {
		return c, err
	}
	if err := dur("warm_evict_after", s.WarmEvictAfter, &c.WarmEvictAfter); err != nil {
		return c, err
	}
	if err := dur("batch_window", s.BatchWindow, &c.BatchWindow); err != nil {
		return c, err
	}
	if err := dur("preload_after", s.PreloadAfter, &c.PreloadAfter); err != nil {
		return c, err
	}
	if s.MaxWaiting != nil {
		c.MaxWaiting = *s.MaxWaiting
	}
	if s.LoadTimeout != nil && c.LoadTimeout.Duration == 0 {
		return c, fmt.Errorf("on_demand.load_timeout must be between %s and %s", minLoadTimeout, maxLoadTimeout)
	}
	if s.MaxWaiting != nil && c.MaxWaiting == 0 {
		return c, fmt.Errorf("on_demand.max_waiting must be 1-%d", maxMaxWaiting)
	}
	return c, c.check()
}

// OnDemandParams is a consistent copy of the on_demand settings; a config
// built in code (tests) without the section gets the defaults where zero
// isn't a valid value.
type OnDemandParams struct {
	Enabled                                   bool
	idleUnload, LoadTimeout, KeepMin          time.Duration
	MaxWaiting                                int
	WarmEvictAfter, BatchWindow, PreloadAfter time.Duration
}

func (cfg *Config) OnDemandParams() OnDemandParams {
	cfg.Mu.RLock()
	c := cfg.OnDemand
	cfg.Mu.RUnlock()
	p := OnDemandParams{Enabled: c.Enabled, idleUnload: c.IdleUnload.Duration, LoadTimeout: c.LoadTimeout.Duration,
		KeepMin: c.KeepMin.Duration, MaxWaiting: c.MaxWaiting, WarmEvictAfter: c.WarmEvictAfter.Duration,
		BatchWindow: c.BatchWindow.Duration, PreloadAfter: c.PreloadAfter.Duration}
	if p.LoadTimeout <= 0 {
		p.LoadTimeout = defaultLoadTimeout
	}
	if p.MaxWaiting <= 0 {
		p.MaxWaiting = defaultMaxWaiting
	}
	return p
}

// LoadMode is how the instance is loaded: always (started at boot, never
// unloaded for idleness or evicted), on_demand or manual. The image reader,
// prompt enhancer and voice models are always-on; an image model is
// always-on unless image_generation says load: on_demand.
func (ic InstanceConf) LoadModeOrDefault() string {
	if ic.Role == RoleImageGen && ic.Load == LoadOnDemand {
		// An image model may load on request (image_generation's
		// load: on_demand); the reader, enhancer and voices stay always-on.
		return LoadOnDemand
	}
	if ic.Role != "" {
		return LoadAlways
	}
	switch ic.Load {
	case LoadAlways, LoadOnDemand, LoadManual:
		return ic.Load
	}
	if ic.AutoStart {
		return LoadAlways
	}
	return LoadManual
}

// BootStart reports whether the instance starts when AI Hub does.
// Image models start themselves once their files are in (Boot).
func (ic InstanceConf) BootStart() bool {
	if ic.Role == RoleImageGen && ic.Load == LoadOnDemand {
		return false
	}
	if ic.Role != "" {
		return ic.AutoStart
	}
	return ic.LoadModeOrDefault() == LoadAlways
}

// SyncLoad keeps auto_start in step with load when load is set, so the file
// says one thing and older readers agree.
func (ic *InstanceConf) SyncLoad() {
	if ic.Load != "" {
		ic.AutoStart = ic.Load == LoadAlways
	}
}

// IdleUnloadFor is how long inst may idle before it is unloaded; 0 = never.
// A home model (preload) never unloads for idleness.
func (p OnDemandParams) IdleUnloadFor(ic InstanceConf) time.Duration {
	if ic.Preload {
		return 0
	}
	if ic.IdleUnload != nil {
		return ic.IdleUnload.Duration
	}
	return p.idleUnload
}

// RAMCacheConf is the ram_cache section (Settings → Keep models in RAM).
type RAMCacheConf struct {
	Enabled bool `yaml:"enabled" json:"enabled"`
	// BudgetGB is how much of the on-request models' files to keep, most
	// recently used first.
	BudgetGB float64 `yaml:"budget_gb" json:"budget_gb"`
	// ReserveGB is RAM never taken: warming stops before MemAvailable would
	// drop below it plus the loaded models' prompt caches (--cache-ram).
	ReserveGB float64 `yaml:"reserve_gb" json:"reserve_gb"`
	// Lock pins the kept files in RAM (mlock), so the kernel can't drop them;
	// needs LimitMEMLOCK=infinity in the service.
	Lock bool `yaml:"lock" json:"lock"`
}

const maxRAMGB = 16384

const defaultRAMReserveGB = 16

func (c RAMCacheConf) check() error {
	switch {
	case c.BudgetGB < 0 || c.BudgetGB > maxRAMGB:
		return fmt.Errorf("ram_cache.budget_gb must be 0-%d", maxRAMGB)
	case c.ReserveGB < 0 || c.ReserveGB > maxRAMGB:
		return fmt.Errorf("ram_cache.reserve_gb must be 0-%d", maxRAMGB)
	case c.Enabled && c.BudgetGB <= 0:
		return fmt.Errorf("ram_cache.budget_gb must be more than 0 to keep models in RAM")
	}
	return nil
}
