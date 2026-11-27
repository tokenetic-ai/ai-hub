package supervisor

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strings"
	"time"
)

// HostAddress is one IPv4 address other machines may use to reach the
// manager, shown in the UI next to the /v1 endpoint.
type HostAddress struct {
	Iface string `json:"iface"`
	IP    string `json:"ip"`
	Kind  string `json:"kind"` // lan, vpn, other or virtual
}

var cgnat = &net.IPNet{IP: net.IPv4(100, 64, 0, 0), Mask: net.CIDRMask(10, 32)}

// virtualIfaces are networks inside this machine: virtual machines,
// containers and macOS Internet Sharing (bridge100 and up; bridge0 is the
// Thunderbolt bridge). Other devices at home can't reach their addresses, so
// they go last, after the Wi-Fi or Ethernet address people should use.
var virtualIfaces = []string{"bridge1", "vmnet", "vmenet", "docker", "br-", "veth", "virbr", "vboxnet", "lxcbr", "lxdbr", "cni", "podman"}

func addressKind(iface string, ip net.IP) string {
	name := strings.ToLower(iface)
	for _, p := range virtualIfaces {
		if strings.HasPrefix(name, p) {
			return "virtual"
		}
	}
	for _, p := range []string{"utun", "tun", "tap", "wg", "tailscale", "zt", "ppp", "ipsec"} {
		if strings.HasPrefix(name, p) {
			return "vpn"
		}
	}
	if cgnat.Contains(ip) {
		return "vpn"
	}
	if ip.IsPrivate() {
		return "lan"
	}
	return "other"
}

func HostAddresses() []HostAddress {
	out := []HostAddress{}
	ifaces, err := net.Interfaces()
	if err != nil {
		return out
	}
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			n, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip := n.IP.To4()
			if ip == nil || ip.IsLinkLocalUnicast() {
				continue
			}
			out = append(out, HostAddress{Iface: ifc.Name, IP: ip.String(), Kind: addressKind(ifc.Name, ip)})
		}
	}
	sortAddresses(out)
	return out
}

// sortAddresses puts the addresses other devices are likeliest to reach
// first: home network, then VPN, then the rest, virtual networks last.
func sortAddresses(out []HostAddress) {
	rank := map[string]int{"lan": 0, "vpn": 1, "other": 2, "virtual": 3}
	sort.SliceStable(out, func(i, j int) bool {
		if rank[out[i].Kind] != rank[out[j].Kind] {
			return rank[out[i].Kind] < rank[out[j].Kind]
		}
		return out[i].Iface < out[j].Iface
	})
}

// InstanceProps is what the chat UI needs to know about a running model.
type InstanceProps struct {
	NCtx     int    `json:"n_ctx"`
	Slots    int    `json:"slots"`
	Vision   bool   `json:"vision"`
	Audio    bool   `json:"audio"`
	Thinking bool   `json:"thinking"`
	Build    string `json:"build,omitempty"`
	// Tools: the chat template can call tools (chat_template_caps), and
	// whether it calls several at once and keeps earlier reasoning.
	Tools             bool `json:"tools"`
	ParallelTools     bool `json:"parallel_tools,omitempty"`
	PreserveReasoning bool `json:"preserve_reasoning,omitempty"`
	// Cached: the model isn't running; these are from its last run.
	Cached bool `json:"cached,omitempty"`
	// Sampling is what the instance uses when a request leaves it out
	// (temperature, top_p, min_p, top_k, repeat_penalty), for the chat
	// settings' placeholders.
	Sampling map[string]float64 `json:"sampling,omitempty"`
}

// templateThinks guesses from the chat template whether the model reasons
// before answering (Qwen3, DeepSeek-R1, gpt-oss, Magistral and similar).
func templateThinks(tmpl string) bool {
	for _, marker := range []string{"enable_thinking", "<think>", "reasoning_content", "<|channel|>", "[THINK]"} {
		if strings.Contains(tmpl, marker) {
			return true
		}
	}
	return false
}

// propsEntry is an instance's last /props answer and the run (start time)
// it came from.
type propsEntry struct {
	p   InstanceProps
	run time.Time
}

// FetchProps asks the running model's llama-server for its props and keeps
// the answer (LastProps).
func (inst *Instance) FetchProps(ctx context.Context) (InstanceProps, error) {
	var p InstanceProps
	if inst.Remote != nil {
		return inst.Remote.Props, nil
	}
	if s := inst.State(); s != StateRunning {
		return p, fmt.Errorf("%s is %s", inst.Conf.Name, s)
	}
	run := inst.StartedAt()
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, inst.BaseURL()+"/props", nil)
	if err != nil {
		return p, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return p, fmt.Errorf("reading %s props: %w", inst.Conf.Name, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return p, fmt.Errorf("%s props: %s", inst.Conf.Name, resp.Status)
	}
	var raw struct {
		DGS struct {
			NCtx   int            `json:"n_ctx"`
			Params map[string]any `json:"params"`
		} `json:"default_generation_settings"`
		NCtx       int `json:"n_ctx"`
		TotalSlots int `json:"total_slots"`
		Modalities struct {
			Vision bool `json:"vision"`
			Audio  bool `json:"audio"`
		} `json:"modalities"`
		ChatTemplate string `json:"chat_template"`
		Caps         *struct {
			Tools             bool `json:"supports_tool_calls"`
			ParallelTools     bool `json:"supports_parallel_tool_calls"`
			PreserveReasoning bool `json:"supports_preserve_reasoning"`
		} `json:"chat_template_caps"`
		BuildInfo string `json:"build_info"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&raw); err != nil {
		return p, fmt.Errorf("%s props: %w", inst.Conf.Name, err)
	}
	p.NCtx = raw.DGS.NCtx
	if p.NCtx == 0 {
		p.NCtx = raw.NCtx
	}
	p.Slots, p.Vision, p.Audio = raw.TotalSlots, raw.Modalities.Vision, raw.Modalities.Audio
	p.Thinking, p.Build = templateThinks(raw.ChatTemplate), raw.BuildInfo
	if c := raw.Caps; c != nil {
		p.Tools, p.ParallelTools, p.PreserveReasoning = c.Tools, c.ParallelTools, c.PreserveReasoning
	}
	for _, k := range []string{"temperature", "top_p", "min_p", "top_k", "repeat_penalty"} {
		if v, ok := raw.DGS.Params[k].(float64); ok {
			if p.Sampling == nil {
				p.Sampling = map[string]float64{}
			}
			p.Sampling[k] = v
		}
	}
	inst.RawProps.Store(&propsEntry{p: p, run: run})
	return p, nil
}

// Props is FetchProps once per run: the props of this run when they were
// already read.
func (inst *Instance) Props(ctx context.Context) (InstanceProps, error) {
	if inst.Remote != nil {
		return inst.Remote.Props, nil
	}
	if e := inst.RawProps.Load(); e != nil && inst.State() == StateRunning && e.run.Equal(inst.StartedAt()) {
		return e.p, nil
	}
	return inst.FetchProps(ctx)
}

// LastProps is the last props read from the model, also once it stopped (a
// sleeping on-request model keeps its caps); ok is false when never read.
func (inst *Instance) LastProps() (InstanceProps, bool) {
	if inst.Remote != nil {
		return inst.Remote.Props, true
	}
	e := inst.RawProps.Load()
	if e == nil {
		return InstanceProps{}, false
	}
	return e.p, true
}
