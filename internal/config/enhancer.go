package config

import (
	_ "embed"
	"errors"
	"fmt"
	"strings"
	"time"
)

const EnhancerName = "prompt-enhancer"

const RolePromptEnhancer = "prompt_enhancer"

const defaultEnhancerPort = 9120

const defaultEnhancerCtx = 8192

const defaultEnhancerWait = 2 * time.Minute

// PromptEnhancerConf picks the model that enhances prompts: the image
// reader's (the default, no extra VRAM) or one of its own, run as the
// instance prompt-enhancer.
type PromptEnhancerConf struct {
	Enabled       bool     `yaml:"enabled" json:"enabled"`
	Model         string   `yaml:"model,omitempty" json:"model,omitempty"`
	Port          int      `yaml:"port,omitempty" json:"port,omitempty"`
	GPUIDs        []int    `yaml:"gpu_ids,omitempty" json:"gpu_ids,omitempty"`
	ContextLength int      `yaml:"context_length,omitempty" json:"context_length,omitempty"`
	ExtraArgs     []string `yaml:"extra_args,omitempty" json:"extra_args,omitempty"`
	Timeout       Duration `yaml:"timeout,omitempty" json:"timeout,omitempty"`
}

// UsesReader is true when the image reader enhances prompts: model empty or
// image-reader.
func (c PromptEnhancerConf) UsesReader() bool {
	m := strings.TrimSpace(c.Model)
	return m == "" || strings.EqualFold(m, ReaderName)
}

// ownInstance is true when the enhancer runs a model of its own.
func (c PromptEnhancerConf) ownInstance() bool { return c.Enabled && !c.UsesReader() }

func (c PromptEnhancerConf) port() int {
	if c.Port > 0 {
		return c.Port
	}
	return defaultEnhancerPort
}

func (c PromptEnhancerConf) TimeoutOrDefault() time.Duration {
	if c.Timeout.Duration > 0 {
		return c.Timeout.Duration
	}
	return defaultEnhancerWait
}

// InstanceConf is the prompt-enhancer instance of a model of its own. Its
// extra_args are its own, so flags meant for the chat models (a draft model,
// -np 1) don't reach it.
func (c PromptEnhancerConf) InstanceConf() InstanceConf {
	gpus := append([]int(nil), c.GPUIDs...)
	if len(gpus) == 0 {
		gpus = []int{0}
	}
	ctx := c.ContextLength
	if ctx == 0 {
		ctx = defaultEnhancerCtx
	}
	jinja := true
	extra := append([]string{}, c.ExtraArgs...)
	return InstanceConf{Name: EnhancerName, Model: strings.TrimSpace(c.Model), Port: c.port(), GPUIDs: gpus, AutoStart: true,
		ContextLength: &ctx, Jinja: &jinja, ExtraArgs: &extra, Role: RolePromptEnhancer}
}

func (c PromptEnhancerConf) check() error {
	var errs []error
	if c.UsesReader() {
		if c.Port != 0 || len(c.GPUIDs) > 0 || c.ContextLength != 0 || len(c.ExtraArgs) > 0 {
			errs = append(errs, fmt.Errorf("prompt_enhancer: port, gpu_ids, context_length and extra_args are for a model of its own; with the image reader (the default) set them under image_recognition"))
		}
	} else {
		if err := ValidateModelRef(strings.TrimSpace(c.Model)); err != nil {
			errs = append(errs, fmt.Errorf("prompt_enhancer.model: %w (leave it out to use the image reader, or give owner/repo:QUANT or a .gguf)", err))
		}
		if c.Port != 0 && !validPort(c.Port) {
			errs = append(errs, fmt.Errorf("prompt_enhancer.port must be 1-65535"))
		}
		for _, id := range c.GPUIDs {
			if id < 0 {
				errs = append(errs, fmt.Errorf("prompt_enhancer.gpu_ids: gpu id %d must be >= 0", id))
			}
		}
		if c.ContextLength < 0 {
			errs = append(errs, fmt.Errorf("prompt_enhancer.context_length must be > 0"))
		}
	}
	if c.Timeout.Duration < 0 {
		errs = append(errs, fmt.Errorf("prompt_enhancer.timeout must be >= 0"))
	}
	return errors.Join(errs...)
}

// clash reports an instance that would collide with the prompt enhancer's own
// instance.
func (c PromptEnhancerConf) clash(ic InstanceConf) error {
	if !c.ownInstance() {
		return nil
	}
	if ic.Name == EnhancerName {
		return fmt.Errorf("the name %q belongs to the prompt enhancer (Settings, Add-ons, Prompt enhancer); pick another name", EnhancerName)
	}
	if ic.Port == c.port() {
		return fmt.Errorf("port %d is used by the prompt enhancer (Settings, Add-ons, Prompt enhancer); pick another port", ic.Port)
	}
	return nil
}

// checkAgainst reports what the prompt enhancer needs from the other model
// sections: the image reader when it uses that, else ports and names its own
// instance doesn't share.
func (c PromptEnhancerConf) checkAgainst(cfg *Config) []error {
	if !c.Enabled {
		return nil
	}
	if c.UsesReader() {
		if !cfg.ImageRecognition.Enabled {
			return []error{fmt.Errorf("prompt_enhancer uses the image reader's model: turn on image_recognition too, or set prompt_enhancer.model to run a model of its own")}
		}
		return nil
	}
	var errs []error
	p := c.port()
	if p == cfg.ManagerPort {
		errs = append(errs, fmt.Errorf("prompt_enhancer.port %d is AI Hub's own port", p))
	}
	if r := cfg.ImageRecognition; r.Enabled && r.port() == p {
		errs = append(errs, fmt.Errorf("prompt_enhancer.port %d is the image reader's port", p))
	}
	var others []InstanceConf
	if cfg.ImageGeneration.Enabled {
		for _, e := range cfg.ImageGeneration.Entries() {
			others = append(others, e.InstanceConf())
		}
	}
	if cfg.TextToSpeech.Enabled {
		for _, e := range cfg.TextToSpeech.Entries() {
			others = append(others, e.InstanceConf())
		}
	}
	for _, o := range others {
		if o.Port == p {
			errs = append(errs, fmt.Errorf("prompt_enhancer.port %d is %s's port", p, o.Name))
		}
		if o.Name == EnhancerName {
			errs = append(errs, fmt.Errorf("%s: the name belongs to the prompt enhancer", o.Name))
		}
	}
	return errs
}
