package config

// fetch_url's fetcher (web_tools.fetch): plain HTTP through the SSRF guard
// in webfetch_net.go, content routing (HTML to the extraction, text as it
// is, documents to Tika), a 30-minute page cache and per-host pacing.

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// WebFetchConf is web_tools.fetch: the fetch_url tool.
type WebFetchConf struct {
	Enabled bool `yaml:"enabled" json:"enabled"`
	// Approve is auto (default) or ask: every page waits for the user.
	Approve string `yaml:"approve,omitempty" json:"approve"`
	// Users lets accounts with the user role open pages (default true).
	Users *bool `yaml:"users,omitempty" json:"users,omitempty"`
	// MaxBytes caps what is read of one answer (default 5MB, at most 32MB).
	MaxBytes ByteSize `yaml:"max_bytes,omitempty" json:"max_bytes"`
	// Timeout bounds one fetch with its redirects (default 20s).
	Timeout Duration `yaml:"timeout,omitempty" json:"timeout"`
	// AllowHosts are private hosts the model may open (an intranet wiki):
	// names (wiki.lan, *.corp.lan), addresses or CIDRs. Empty: none. This
	// machine's own addresses are never allowed.
	AllowHosts []string `yaml:"allow_hosts,omitempty" json:"allow_hosts"`
}

const defaultFetchMaxBytes = 5 << 20

const minFetchMaxBytes = 64 << 10

const maxFetchMaxBytes = 32 << 20

const defaultFetchTimeout = 20 * time.Second

func (f WebFetchConf) check() error {
	switch f.Approve {
	case "", ApproveAuto, ApproveAsk:
	default:
		return fmt.Errorf("web_tools.fetch.approve must be auto or ask")
	}
	if n := int64(f.MaxBytes); n != 0 && (n < minFetchMaxBytes || n > maxFetchMaxBytes) {
		return fmt.Errorf("web_tools.fetch.max_bytes must be from 64KB to 32MB (default 5MB)")
	}
	if d := f.Timeout.Duration; d != 0 && (d < 2*time.Second || d > 2*time.Minute) {
		return fmt.Errorf("web_tools.fetch.timeout must be from 2s to 2m (default 20s)")
	}
	return CheckAllowHosts(f.AllowHosts)
}

func (f WebFetchConf) MaxBytesOrDefault() int64 {
	if f.MaxBytes == 0 {
		return defaultFetchMaxBytes
	}
	return int64(f.MaxBytes)
}

func (f WebFetchConf) TimeoutOrDefault() time.Duration {
	if f.Timeout.Duration == 0 {
		return defaultFetchTimeout
	}
	return f.Timeout.Duration
}

func (f WebFetchConf) UsersMay() bool { return f.Users == nil || *f.Users }

// IsZero tells config.yaml's omitempty that fetch is at its default: on
// (DecodeConfig), with nothing else set. A config that never set it stays
// without the section, and anything else is written, an admin's
// enabled: false first of all, so it survives the next start. A field
// added later counts as set, since the whole value is compared.
func (f WebFetchConf) IsZero() bool {
	if len(f.AllowHosts) == 0 {
		f.AllowHosts = nil
	}
	return reflect.DeepEqual(f, WebFetchConf{Enabled: true})
}

// ByteSize is a size in config.yaml: 5MB, 512KB (binary units) or bytes.
type ByteSize int64

var byteSizeRe = regexp.MustCompile(`^(?i)\s*([0-9]+(?:\.[0-9]+)?)\s*(b|k|kb|kib|m|mb|mib|g|gb|gib)?\s*$`)

func ParseByteSize(s string) (ByteSize, error) {
	m := byteSizeRe.FindStringSubmatch(s)
	if m == nil {
		return 0, fmt.Errorf("invalid size %q (like 5MB or 512KB)", s)
	}
	n, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return 0, fmt.Errorf("invalid size %q", s)
	}
	switch strings.ToLower(m[2]) {
	case "k", "kb", "kib":
		n *= 1 << 10
	case "m", "mb", "mib":
		n *= 1 << 20
	case "g", "gb", "gib":
		n *= 1 << 30
	}
	if n > 1<<40 {
		return 0, fmt.Errorf("size %q is too large", s)
	}
	return ByteSize(n), nil
}

func (b ByteSize) String() string {
	switch {
	case b != 0 && b%(1<<20) == 0:
		return fmt.Sprintf("%dMB", b>>20)
	case b != 0 && b%(1<<10) == 0:
		return fmt.Sprintf("%dKB", b>>10)
	}
	return strconv.FormatInt(int64(b), 10)
}

func (b *ByteSize) UnmarshalYAML(value *yaml.Node) error {
	var s string
	if err := value.Decode(&s); err != nil {
		return err
	}
	v, err := ParseByteSize(s)
	if err != nil {
		return err
	}
	*b = v
	return nil
}

func (b ByteSize) MarshalYAML() (interface{}, error) { return b.String(), nil }

func (b ByteSize) MarshalJSON() ([]byte, error) { return json.Marshal(b.String()) }

func (b *ByteSize) UnmarshalJSON(data []byte) error {
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		var n int64
		if err := json.Unmarshal(data, &n); err != nil {
			return fmt.Errorf("invalid size %s", data)
		}
		*b = ByteSize(n)
		return nil
	}
	v, err := ParseByteSize(s)
	if err != nil {
		return err
	}
	*b = v
	return nil
}

func UnmapPrefix(p netip.Prefix) netip.Prefix {
	if p.Addr().Is4In6() && p.Bits() >= 96 {
		return netip.PrefixFrom(p.Addr().Unmap(), p.Bits()-96)
	}
	return p
}

var allowNameRe = regexp.MustCompile(`^(\*\.)?([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)*\.?$`)

// CheckAllowHosts validates web_tools.fetch.allow_hosts.
func CheckAllowHosts(hosts []string) error {
	for _, h := range hosts {
		h = strings.ToLower(strings.TrimSpace(h))
		var p netip.Prefix
		if pp, err := netip.ParsePrefix(h); err == nil {
			p = UnmapPrefix(pp.Masked())
		} else if a, err := netip.ParseAddr(h); err == nil {
			p = netip.PrefixFrom(a.Unmap(), a.Unmap().BitLen())
		} else if allowNameRe.MatchString(h) && h != "localhost" && !strings.HasSuffix(h, ".localhost") {
			continue
		} else {
			return fmt.Errorf("web_tools.fetch.allow_hosts: %q must be a host name (wiki.lan, *.corp.lan), an address or a CIDR (10.0.0.0/8)", h)
		}
		for _, bad := range []netip.Addr{netip.MustParseAddr("127.0.0.1"), netip.IPv6Loopback(), netip.IPv4Unspecified(), netip.IPv6Unspecified()} {
			if p.Contains(bad) {
				return fmt.Errorf("web_tools.fetch.allow_hosts: %q includes %s; this machine's own addresses are never allowed", h, bad)
			}
		}
	}
	return nil
}
