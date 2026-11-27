package config

import (
	"errors"
	"fmt"
	"slices"
)

const defaultPublicConcurrent = 8

// funnelPorts are the only ports Funnel listens on.
var funnelPorts = []int{443, 8443, 10000}

// PublicAPIConf opens /v1 (and nothing else) to the internet through
// Tailscale Funnel, at https://<machine>.<tailnet>.ts.net/v1.
type PublicAPIConf struct {
	TailscaleFunnel bool `yaml:"tailscale_funnel" json:"tailscale_funnel"`
	// TailscaleBin is the tailscale CLI; empty looks in PATH, then in the
	// macOS app.
	TailscaleBin string `yaml:"tailscale_bin,omitempty" json:"tailscale_bin,omitempty"`
	HTTPSPort    int    `yaml:"https_port,omitempty" json:"https_port,omitempty"`
	// MaxConcurrent caps requests from the internet running at once, over
	// all keys, so outside users can't take every slot.
	MaxConcurrent int `yaml:"max_concurrent,omitempty" json:"max_concurrent,omitempty"`
}

func (p PublicAPIConf) check() error {
	var errs []error
	if p.HTTPSPort != 0 && !slices.Contains(funnelPorts, p.HTTPSPort) {
		errs = append(errs, fmt.Errorf("public_api.https_port must be 443, 8443 or 10000 (the ports Funnel offers)"))
	}
	if p.MaxConcurrent < 0 {
		errs = append(errs, fmt.Errorf("public_api.max_concurrent must be >= 0"))
	}
	return errors.Join(errs...)
}

func (p PublicAPIConf) Port() int {
	if p.HTTPSPort == 0 {
		return 443
	}
	return p.HTTPSPort
}

func (p PublicAPIConf) MaxConcurrentOrDefault() int {
	if p.MaxConcurrent == 0 {
		return defaultPublicConcurrent
	}
	return p.MaxConcurrent
}
