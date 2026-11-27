package hfcache

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
)

// modelDisplayName drops ".gguf" and any -NNNNN-of-NNNNN split suffix.
func modelDisplayName(name string) string {
	return strings.TrimSuffix(supervisor.ModelPartRe.ReplaceAllString(name, ".gguf"), ".gguf")
}

// modelSizeMB is the total size of all of a model's parts (following
// symlinks into the HF blob store).
func modelSizeMB(path string) int64 {
	var total int64
	for _, p := range supervisor.ModelParts(path) {
		if fi, err := os.Stat(p); err == nil {
			total += fi.Size()
		}
	}
	return total / (1024 * 1024)
}

type CachedModel struct {
	Name     string `json:"name"`
	FileName string `json:"file_name"`
	SizeMB   int64  `json:"size_mb"`
	Path     string `json:"path"`
	// Projector marks an mmproj file: listed so it can be deleted, but not
	// something an instance can load as its model.
	Projector bool `json:"projector,omitempty"`
	// Disk indexes the disks list of GET /api/models, -1 when unknown.
	Disk int `json:"disk"`
	// RAMPct: how much of it the RAM tier holds in RAM (tracked files only).
	RAMPct *int `json:"ram_pct,omitempty"`
}

// GetCacheDir is where downloads are saved (shown in the Models tab).
func GetCacheDir() string {
	return config.HuggingfaceHubDir()
}

func ScanCachedModels(extraDirs []string) ([]CachedModel, error) {
	seen := make(map[string]bool)
	var models []CachedModel
	add := func(found []CachedModel) {
		for _, m := range found {
			if seen[m.Path] {
				continue
			}
			seen[m.Path] = true
			models = append(models, m)
		}
	}

	add(scanHuggingfaceCache(config.HuggingfaceHubDir()))
	for _, dir := range supervisor.LegacyLlamaCacheDirs() {
		add(scanFlatGGUFDir(dir))
	}
	for _, dir := range extraDirs {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			continue
		}
		add(scanModelTree(dir))
	}

	return models, nil
}

// scanModelTree walks `root` recursively and reports every .gguf file. For
// multi-part GGUFs (e.g. ...-00001-of-00004.gguf), only the first part is
// reported and the -NNNNN-of-NNNNN suffix is stripped from the display name,
// since that's the file you pass to llama-server -m. Symlinked directories,
// including root itself, are followed (models often live on another disk
// behind a link); each real directory is visited once, so loops terminate.
func scanModelTree(root string) []CachedModel {
	cleanRoot := filepath.Clean(root)
	var models []CachedModel
	visited := map[string]bool{}
	var walk func(dir string)
	walk = func(dir string) {
		real, err := filepath.EvalSymlinks(dir)
		if err != nil || visited[real] {
			return
		}
		visited[real] = true
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, e := range entries {
			p := filepath.Join(dir, e.Name())
			isDir := e.IsDir()
			if e.Type()&fs.ModeSymlink != 0 {
				fi, err := os.Stat(p)
				if err != nil {
					continue
				}
				isDir = fi.IsDir()
			}
			if isDir {
				walk(p)
				continue
			}
			if !strings.HasSuffix(e.Name(), ".gguf") || !supervisor.IsListedPart(e.Name()) {
				continue
			}
			if _, err := os.Stat(p); err != nil {
				continue
			}
			rel, err := filepath.Rel(cleanRoot, p)
			if err != nil {
				rel = e.Name()
			}
			models = append(models, CachedModel{
				Name:      modelDisplayName(rel),
				FileName:  e.Name(),
				SizeMB:    modelSizeMB(p),
				Path:      p,
				Projector: supervisor.IsProjector(e.Name()),
			})
		}
	}
	walk(cleanRoot)
	return models
}

func scanFlatGGUFDir(dir string) []CachedModel {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var models []CachedModel
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".gguf") || !supervisor.IsListedPart(e.Name()) {
			continue
		}
		p := filepath.Join(dir, e.Name())
		models = append(models, CachedModel{
			Name:      modelDisplayName(e.Name()),
			FileName:  e.Name(),
			SizeMB:    modelSizeMB(p),
			Path:      p,
			Projector: supervisor.IsProjector(e.Name()),
		})
	}
	return models
}

// DeleteCachedModel removes a cached model, all parts of it if it is split.
// Two layouts are supported:
//   - flat legacy: <dir>/<file>.gguf — the files are unlinked.
//   - HF hub: <hub>/models--<org>--<repo>/snapshots/<rev>/[<subdir>/]<file>.gguf —
//     each symlink and the blob it points to are removed, then directories
//     left empty are pruned, up to the repo dir once no snapshot remains.
//
// The path MUST live inside a recognized cache dir; arbitrary paths are rejected.
func DeleteCachedModel(path string) error {
	clean := filepath.Clean(path)
	if !strings.HasSuffix(clean, ".gguf") {
		return fmt.Errorf("path must end in .gguf")
	}

	if !pathInsideCache(clean) {
		return fmt.Errorf("path is outside the model cache")
	}

	hub := filepath.Clean(config.HuggingfaceHubDir())
	inHub := strings.HasPrefix(clean, hub+string(os.PathSeparator))
	var firstErr error
	for _, part := range supervisor.ModelParts(clean) {
		var err error
		if inHub {
			err = removeHubFile(part)
		} else {
			err = os.Remove(part)
		}
		if err != nil && !os.IsNotExist(err) && firstErr == nil {
			firstErr = err
		}
	}
	if inHub {
		pruneHubDirs(filepath.Dir(clean), hub)
	}
	return firstErr
}

func pathInsideCache(clean string) bool {
	for _, root := range append(supervisor.LegacyLlamaCacheDirs(), config.HuggingfaceHubDir()) {
		if rootClean := filepath.Clean(root); strings.HasPrefix(clean, rootClean+string(os.PathSeparator)) {
			return true
		}
	}
	return false
}

// removeHubFile removes a snapshot entry and, if it is a symlink, the blob it
// points to.
func removeHubFile(snapshotFile string) error {
	if target, err := filepath.EvalSymlinks(snapshotFile); err == nil && target != snapshotFile {
		_ = os.Remove(target)
	}
	return os.Remove(snapshotFile)
}

// pruneHubDirs removes directories under a repo's snapshots/ that the delete
// left empty, then the whole repo dir if no snapshot remains.
func pruneHubDirs(dir, hub string) {
	sep := string(os.PathSeparator)
	for d := dir; strings.HasPrefix(d, hub+sep) && filepath.Base(d) != "snapshots" && filepath.Dir(d) != hub; d = filepath.Dir(d) {
		if !isEmptyDir(d) {
			break
		}
		_ = os.Remove(d)
	}
	repo := dir
	for strings.HasPrefix(repo, hub+sep) && filepath.Dir(repo) != hub {
		repo = filepath.Dir(repo)
	}
	if filepath.Dir(repo) == hub && strings.HasPrefix(filepath.Base(repo), "models--") && isLeftoverRepoEmpty(repo) {
		_ = os.RemoveAll(repo)
	}
}

func isEmptyDir(p string) bool {
	entries, err := os.ReadDir(p)
	return err == nil && len(entries) == 0
}

func isLeftoverRepoEmpty(repoDir string) bool {
	snaps := filepath.Join(repoDir, "snapshots")
	entries, err := os.ReadDir(snaps)
	if err == nil && len(entries) > 0 {
		return false
	}
	return true
}

// scanHuggingfaceCache walks ~/.cache/huggingface/hub/models--<org>--<repo>/snapshots/<rev>/*.gguf
// and returns one entry per .gguf file. Snapshot files are symlinks into blobs/;
// we follow them via os.Stat so SizeMB reflects the real file size.
func scanHuggingfaceCache(root string) []CachedModel {
	var models []CachedModel
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	for _, repo := range entries {
		if !repo.IsDir() || !strings.HasPrefix(repo.Name(), "models--") {
			continue
		}
		repoDir := filepath.Join(root, repo.Name())
		snapsDir := filepath.Join(repoDir, "snapshots")
		repoName := strings.ReplaceAll(strings.TrimPrefix(repo.Name(), "models--"), "--", "/")

		_ = filepath.WalkDir(snapsDir, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.IsDir() {
				return nil
			}
			if !strings.HasSuffix(d.Name(), ".gguf") || !supervisor.IsListedPart(d.Name()) {
				return nil
			}
			if _, err := os.Stat(p); err != nil {
				return nil
			}
			models = append(models, CachedModel{
				Name:      repoName + "/" + modelDisplayName(d.Name()),
				FileName:  d.Name(),
				SizeMB:    modelSizeMB(p),
				Path:      p,
				Projector: supervisor.IsProjector(d.Name()),
			})
			return nil
		})
	}
	return models
}

// DiskUsage is one filesystem that holds models or the downloads folder.
type DiskUsage struct {
	Mount     string `json:"mount"`
	TotalMB   int64  `json:"total_mb"`
	FreeMB    int64  `json:"free_mb"`
	ModelsMB  int64  `json:"models_mb"`
	Downloads bool   `json:"downloads,omitempty"`
}

// fileKey names a file on disk however it is reached: HF snapshots of two
// revisions link one blob, and repos may hard-link each other's files.
type fileKey struct {
	dev, ino uint64
	path     string // where there are no inodes: the path, symlinks resolved
}

// UniqueModels drops the models whose file another model in the list is
// already (by fileKey; one that can't be read stays).
func UniqueModels(models []CachedModel) []CachedModel {
	seen := map[fileKey]bool{}
	out := make([]CachedModel, 0, len(models))
	for _, m := range models {
		if k, ok := fileKeyOf(m.Path); ok {
			if seen[k] {
				continue
			}
			seen[k] = true
		}
		out = append(out, m)
	}
	return out
}

// ScanDiskUsage groups models by the filesystem they live on, with the downloads
// folder's filesystem first even before anything is downloaded to it. It
// returns each model's index into the disks, -1 when it couldn't be read. A
// file listed twice (see fileKey) counts once.
func ScanDiskUsage(models []CachedModel, downloadDir string) ([]DiskUsage, []int) {
	var disks []DiskUsage
	byDev := map[uint64]int{}
	add := func(path string) int {
		dev, total, free, err := fsStat(path)
		if err != nil {
			return -1
		}
		if i, ok := byDev[dev]; ok {
			return i
		}
		byDev[dev] = len(disks)
		disks = append(disks, DiskUsage{Mount: mountPoint(path, dev), TotalMB: int64(total >> 20), FreeMB: int64(free >> 20)})
		return len(disks) - 1
	}
	if i := add(existingParent(downloadDir)); i >= 0 {
		disks[i].Downloads = true
	}
	idx := make([]int, len(models))
	seen := map[fileKey]bool{}
	for k, m := range models {
		idx[k] = add(m.Path)
		if idx[k] < 0 {
			continue
		}
		if key, ok := fileKeyOf(m.Path); ok {
			if seen[key] {
				continue
			}
			seen[key] = true
		}
		disks[idx[k]].ModelsMB += m.SizeMB
	}
	return disks, idx
}

// mountPoint walks up from path while the parent is on the same device.
func mountPoint(path string, dev uint64) string {
	p := filepath.Clean(path)
	for {
		parent := filepath.Dir(p)
		if parent == p {
			return p
		}
		if d, _, _, err := fsStat(parent); err != nil || d != dev {
			return p
		}
		p = parent
	}
}

// existingParent is the nearest directory that exists, since the download
// cache isn't created until the first download.
func existingParent(dir string) string {
	p := filepath.Clean(dir)
	for {
		if _, err := os.Stat(p); err == nil {
			return p
		}
		parent := filepath.Dir(p)
		if parent == p {
			return p
		}
		p = parent
	}
}
