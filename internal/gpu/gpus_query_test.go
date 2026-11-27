package gpu

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Vulkan is the default backend, and before this the dashboard showed no GPU
// stats on it at all. rocm-smi's cards are renumbered by PCI bus, the order
// the Vulkan loader (and so GGML_VK_VISIBLE_DEVICES) uses.
func TestVulkanUsesROCmSMIInPCIOrder(t *testing.T) {
	const out = `{
 "card0": {"Card Series": "MI50 on bus 11", "PCI Bus": "0000:11:00.0", "GPU use (%)": "10"},
 "card1": {"Card Series": "MI50 on bus 0B", "PCI Bus": "0000:0B:00.0", "GPU use (%)": "97"}
}`
	withTools(t, map[string]bool{"rocm-smi": true}, func(name string, _ ...string) ([]byte, error) {
		if name != "rocm-smi" {
			t.Errorf("ran %s", name)
		}
		return []byte(out), nil
	})
	stats, errMsg := ReadGPUs("vulkan")
	if errMsg != "" || len(stats) != 2 {
		t.Fatalf("stats %+v, err %q", stats, errMsg)
	}
	if stats[0].Index != 0 || stats[0].Name != "MI50 on bus 0B" || stats[1].Name != "MI50 on bus 11" {
		t.Errorf("want PCI bus order, not rocm-smi card order: %+v", stats)
	}
	if m := pciBusOrder([]byte(`{"card0": {"PCI Bus": "N/A"}}`)); m != nil {
		t.Errorf("a card without a bus keeps rocm-smi's order, got %v", m)
	}
}

func TestVulkanFallsBackToNvidiaSMIAndToNothing(t *testing.T) {
	withTools(t, map[string]bool{"nvidia-smi": true}, func(name string, _ ...string) ([]byte, error) {
		return []byte("0, NVIDIA RTX 3090, 88, 20000, 24576, 71, 310.5\n"), nil
	})
	stats, _ := ReadGPUs("vulkan")
	if len(stats) != 1 || stats[0].UtilPct != 88 || stats[0].TempC != 71 {
		t.Fatalf("nvidia-smi on vulkan: %+v", stats)
	}

	withTools(t, nil, func(name string, _ ...string) ([]byte, error) {
		t.Errorf("no tool is installed, but %s ran", name)
		return nil, errors.New("unreachable")
	})
	if stats, errMsg := ReadGPUs("vulkan"); len(stats) != 0 || errMsg != "" {
		t.Errorf("without a vendor tool there is nothing to show and nothing to report: %+v %q", stats, errMsg)
	}
}

// The chat polls GPUs faster while a reply is generating; with several tabs
// open the expired cache must not start one SMI process per request.
func TestReadGPUsRunsOneToolAtATime(t *testing.T) {
	var runs atomic.Int32
	withTools(t, nil, func(string, ...string) ([]byte, error) {
		runs.Add(1)
		time.Sleep(30 * time.Millisecond)
		return []byte("0, GPU, 50, 1, 2, 40, 100\n"), nil
	})
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() { defer wg.Done(); ReadGPUs("cuda") }()
	}
	wg.Wait()
	if n := runs.Load(); n != 1 {
		t.Errorf("nvidia-smi ran %d times for 8 concurrent requests", n)
	}
	// A backend change in settings must not be answered from the old cache.
	ReadGPUs("vulkan")
	if stats, _ := ReadGPUs("vulkan"); len(stats) != 0 {
		t.Errorf("vulkan without tools served cached cuda stats: %+v", stats)
	}
}

const ioregM2 = `+-o AGXAcceleratorG14X  <class AGXAcceleratorG14X, id 0x1000003c5, registered, matched, active, busy 0 (0 ms), retain 75>
    {
      "IOClass" = "AGXAcceleratorG14X"
      "PerformanceStatistics" = {"In use system memory (driver)"=0,"Alloc system memory"=9564962816,"Tiler Utilization %"=44,"Renderer Utilization %"=43,"Device Utilization %"=44,"In use system memory"=2843033600}
      "model" = "Apple M2 Max"
      "gpu-core-count" = 38
    }
`

func TestParseIOReg(t *testing.T) {
	stats := parseIOReg([]byte(ioregM2), 65536)
	if len(stats) != 1 {
		t.Fatalf("got %+v", stats)
	}
	g := stats[0]
	if g.Name != "Apple M2 Max" || g.UtilPct != 44 || g.MemUsedMB != 2711 || g.MemTotalMB != 65536 || g.TempC != 0 || g.Backend != "metal" {
		t.Errorf("got %+v", g)
	}
	if got := parseIOReg([]byte("+-o IOAccelerator\n {}\n"), 0); len(got) != 0 {
		t.Errorf("an accelerator without statistics is skipped, got %+v", got)
	}
}

func withTools(t *testing.T, onPath map[string]bool, run func(name string, args ...string) ([]byte, error)) {
	t.Helper()
	t.Cleanup(StubTools(onPath, run))
}
