package hfcache

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDiskUsageGroupsModelsByFilesystem(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a.gguf"), filepath.Join(dir, "sub", "b.gguf")
	os.MkdirAll(filepath.Dir(b), 0o755)
	os.WriteFile(a, nil, 0o644)
	os.WriteFile(b, nil, 0o644)
	models := []CachedModel{{Path: a, SizeMB: 1200}, {Path: b, SizeMB: 300}, {Path: filepath.Join(dir, "gone.gguf"), SizeMB: 5}}

	disks, idx := ScanDiskUsage(models, filepath.Join(dir, "not", "created", "yet"))
	if len(disks) != 1 {
		t.Fatalf("one temp dir is one filesystem, got %+v", disks)
	}
	d := disks[0]
	if !d.Downloads || d.ModelsMB != 1500 || d.TotalMB <= 0 || d.FreeMB <= 0 || d.FreeMB > d.TotalMB {
		t.Errorf("disk %+v", d)
	}
	if idx[0] != 0 || idx[1] != 0 || idx[2] != -1 {
		t.Errorf("model disk indices %v; a missing file is unknown", idx)
	}
	if d.Mount == "" || !filepath.IsAbs(d.Mount) {
		t.Errorf("mount %q", d.Mount)
	}
	if rel, err := filepath.Rel(d.Mount, dir); err != nil || rel == ".." || filepath.IsAbs(rel) {
		t.Errorf("mount %q should contain %q", d.Mount, dir)
	}
}
