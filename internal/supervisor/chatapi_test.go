package supervisor

import (
	"net"
	"testing"
)

func TestAddressKind(t *testing.T) {
	for _, tc := range []struct{ iface, ip, want string }{
		{"en0", "192.168.1.50", "lan"}, {"eth0", "10.0.0.4", "lan"}, {"utun3", "10.8.0.1", "vpn"},
		{"tailscale0", "100.101.1.2", "vpn"}, {"en0", "100.64.3.3", "vpn"}, {"en0", "8.8.8.8", "other"},
		{"bridge100", "192.168.64.1", "virtual"}, {"docker0", "172.17.0.1", "virtual"}, {"vmnet8", "172.16.20.1", "virtual"},
		{"br-3f2a", "172.18.0.1", "virtual"}, {"bridge0", "192.168.2.1", "lan"}, {"virbr0", "192.168.122.1", "virtual"},
	} {
		if got := addressKind(tc.iface, net.ParseIP(tc.ip)); got != tc.want {
			t.Errorf("%s %s: %s, want %s", tc.iface, tc.ip, got, tc.want)
		}
	}
	// On a Mac with a VM running, the Wi-Fi address must come before the
	// VM bridge (bridge100 sorts before en0 by name).
	addrs := []HostAddress{
		{Iface: "bridge100", IP: "192.168.64.1", Kind: addressKind("bridge100", net.ParseIP("192.168.64.1"))},
		{Iface: "utun4", IP: "10.8.0.2", Kind: addressKind("utun4", net.ParseIP("10.8.0.2"))},
		{Iface: "en0", IP: "192.168.8.157", Kind: addressKind("en0", net.ParseIP("192.168.8.157"))},
	}
	sortAddresses(addrs)
	if addrs[0].Iface != "en0" || addrs[1].Iface != "utun4" || addrs[2].Iface != "bridge100" {
		t.Errorf("order: %+v", addrs)
	}
	if !templateThinks("{% if enable_thinking %}") || templateThinks("{{ messages }}") {
		t.Error("templateThinks")
	}
}
