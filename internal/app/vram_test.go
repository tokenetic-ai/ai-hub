package app

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/tokenetic-ai/ai-hub/internal/procgroup"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
)

// kfdNode is one node of a fake KFD topology: gpu_id 0 is a CPU.
type kfdNode struct {
	gpuID, bus int
}

// writeKFDTopology lays out <root>/topology/nodes/<n>/{gpu_id,properties} the
// way amdgpu does (location_id = bus<<8 | dev<<3 | fn, in decimal).
func writeKFDTopology(root string, nodes []kfdNode) error {
	for n, nd := range nodes {
		dir := filepath.Join(root, "topology", "nodes", strconv.Itoa(n))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, "gpu_id"), []byte(strconv.Itoa(nd.gpuID)+"\n"), 0o644); err != nil {
			return err
		}
		props := fmt.Sprintf("cpu_cores_count 0\nsimd_count 240\nlocation_id %d\ndomain 0\ndrm_render_minor %d\n", nd.bus<<8, 128+n)
		if err := os.WriteFile(filepath.Join(dir, "properties"), []byte(props), 0o644); err != nil {
			return err
		}
	}
	return os.MkdirAll(filepath.Join(root, "proc"), 0o755)
}

// stubKFD points the KFD reader at a fake tree with fake process groups.
func stubKFD(t *testing.T, root string, groups map[int]int) {
	t.Helper()
	oldRoot, oldPgid, oldBus := supervisor.KfdRoot, procgroup.PgidOf, supervisor.KfdBusIndex
	supervisor.KfdRoot = root
	supervisor.KfdBusIndex = func() map[int]int { return nil }
	if groups != nil {
		procgroup.PgidOf = func(pid int) (int, error) {
			if pg, ok := groups[pid]; ok {
				return pg, nil
			}
			return 0, errors.New("no such process")
		}
	}
	t.Cleanup(func() { supervisor.KfdRoot, procgroup.PgidOf, supervisor.KfdBusIndex = oldRoot, oldPgid, oldBus })
}
