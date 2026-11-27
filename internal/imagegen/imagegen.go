package imagegen

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/enhancer"
	"github.com/tokenetic-ai/ai-hub/internal/hfcache"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
	"github.com/tokenetic-ai/ai-hub/internal/textx"
)

// Image generation (image_generation in config.yaml) runs stable-diffusion.cpp's
// sd-server, one process per image model. Picked in the chat, a model turns
// each message into a picture saved with that version of the reply; images
// attached to the message go along as references, which edits them.

const (
	MaxGenImageBytes  = 32 << 20
	ImageJobFailLimit = 10
)

// StateDownloading is what /api/status reports for an image model while its
// files are being fetched; the instance itself is stopped meanwhile.
const StateDownloading supervisor.InstanceState = "downloading"

// ImagePollEvery is how often a generation's job is polled. Var for tests.
var ImagePollEvery = 400 * time.Millisecond

// ImageGen fetches the image models' files, starts them, and runs
// generations for the chat. It is nil when image_generation is off.
type ImageGen struct {
	mgr    *supervisor.Manager
	Models []config.ImageEntry
	byName map[string]config.ImageEntry
	http   *http.Client

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	// One download runs at a time, model after model, so a file two models
	// share is fetched once.
	mu       sync.Mutex
	running  bool
	queue    []string
	waiting  map[string]bool
	fetchErr map[string]string
	current  string
	file     string
	done     int64 // bytes of the current model's download so far
	total    int64

	lmu   sync.Mutex
	loras map[string]cachedLoRAs
}

func NewImageGen(c config.ImageGenConf, mgr *supervisor.Manager) *ImageGen {
	if !c.Enabled {
		return nil
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil // sd-server is our own child process
	ctx, cancel := context.WithCancel(context.Background())
	g := &ImageGen{
		mgr: mgr, Models: c.Entries(), byName: map[string]config.ImageEntry{}, ctx: ctx, cancel: cancel,
		waiting: map[string]bool{}, fetchErr: map[string]string{}, loras: map[string]cachedLoRAs{},
		http: &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
	}
	for _, e := range g.Models {
		g.byName[e.Name] = e
	}
	return g
}

// Close stops a download in progress and waits for it to give up.
func (g *ImageGen) Close() {
	g.cancel()
	g.wg.Wait()
}

func (g *ImageGen) Model(name string) (config.ImageEntry, bool) {
	e, ok := g.byName[name]
	return e, ok
}

// Pick finds an image model by instance name or preset name; "" is the first.
func (g *ImageGen) Pick(name string) (config.ImageEntry, bool) {
	if name == "" {
		return g.Models[0], true
	}
	if e, ok := g.byName[name]; ok {
		return e, true
	}
	for _, e := range g.Models {
		if e.Key == name {
			return e, true
		}
	}
	return config.ImageEntry{}, false
}

func (g *ImageGen) Names() []string {
	out := make([]string, len(g.Models))
	for i, e := range g.Models {
		out[i] = e.Name
	}
	return out
}

type ImageDownload struct {
	File    string `json:"file,omitempty"`
	DoneMB  int64  `json:"done_mb"`
	TotalMB int64  `json:"total_mb"`
	Queued  bool   `json:"queued,omitempty"` // waits for another model's download
}

// ImageModelStatus is what /api/status says about one image model.
type ImageModelStatus struct {
	Instance string                   `json:"instance"`
	Preset   string                   `json:"preset"`
	Model    string                   `json:"model"`
	Ref      string                   `json:"ref"`
	License  string                   `json:"license"`
	Steps    int                      `json:"steps"`
	Edit     config.EditMode          `json:"edit"`
	MaxRefs  int                      `json:"max_refs,omitempty"`
	Align    int                      `json:"align"`
	State    supervisor.InstanceState `json:"state"`
	Error    string                   `json:"error,omitempty"`
	Download *ImageDownload           `json:"download,omitempty"`
	// Load is on_demand for a model that loads when a picture is asked for.
	Load string `json:"load,omitempty"`
	// LoRAs can be picked in the chat; LoraDir is where the user's own go,
	// "" until lora_dir is set; LoraFixed names the preset's own LoRA.
	LoRAs     []config.LoraChoice `json:"loras"`
	LoraDir   string              `json:"lora_dir,omitempty"`
	LoraFixed string              `json:"lora_fixed,omitempty"`
}

func (g *ImageGen) Status() []ImageModelStatus {
	out := make([]ImageModelStatus, 0, len(g.Models))
	for _, e := range g.Models {
		p := e.Preset
		st := ImageModelStatus{Instance: e.Name, Preset: e.Key, Model: p.Label, Ref: p.Ref, License: p.License, Steps: p.Steps,
			Edit: p.Edit, MaxRefs: p.MaxRefs, Align: p.Align, State: supervisor.StateStopped, LoRAs: g.loraList(e)}
		if e.OnDemand() {
			st.Load = config.LoadOnDemand
		}
		if e.LoraDir != "" {
			st.LoraDir = e.LoraRoot()
		}
		if p.LoRA != "" {
			st.LoraFixed = config.ImageLoRAs[p.LoRA].Label
		}
		if inst := g.mgr.Get(e.Name); inst != nil {
			s := inst.Status()
			st.State, st.Error = s.State, s.LastError
		}
		g.mu.Lock()
		switch {
		case g.waiting[e.Name] && g.current == e.Name:
			st.State, st.Error = StateDownloading, ""
			st.Download = &ImageDownload{File: g.file, DoneMB: g.done >> 20, TotalMB: g.total >> 20}
		case g.waiting[e.Name]:
			st.State, st.Error = StateDownloading, ""
			st.Download = &ImageDownload{Queued: true}
		case g.fetchErr[e.Name] != "" && (st.State == supervisor.StateStopped || st.State == supervisor.StateCrashed):
			st.Error = g.fetchErr[e.Name]
		}
		g.mu.Unlock()
		out = append(out, st)
	}
	return out
}

// Boot starts every always-on image model when AI Hub starts,
// downloading any missing file first; an on-request one only gets its files
// (it loads when a picture is asked for). It returns at once; downloads run
// in the background.
func (g *ImageGen) Boot() {
	for _, e := range g.Models {
		if g.Fetch(e.Name) || e.OnDemand() {
			continue
		}
		if err := g.mgr.StartInstance(e.Name); err != nil {
			log.Printf("[%s] failed to start: %v", e.Name, err)
		}
	}
}

// Fetch queues a download of the model's missing files, unless it is already
// queued, and starts the model once they are all there. It reports whether a
// download is pending; false means every file is already on disk.
func (g *ImageGen) Fetch(name string) bool {
	e, ok := g.byName[name]
	if !ok {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.waiting[name] {
		return true
	}
	if g.ctx.Err() != nil || (len(e.Missing()) == 0 && e.LoraReady()) {
		return false
	}
	g.waiting[name] = true
	delete(g.fetchErr, name)
	g.queue = append(g.queue, name)
	if !g.running {
		g.running = true
		g.wg.Add(1)
		go g.run()
	}
	return true
}

func (g *ImageGen) run() {
	defer g.wg.Done()
	for {
		g.mu.Lock()
		if len(g.queue) == 0 || g.ctx.Err() != nil {
			for _, n := range g.queue {
				delete(g.waiting, n)
				g.fetchErr[n] = "download stopped: AI Hub is shutting down"
			}
			g.queue, g.running, g.current = nil, false, ""
			g.mu.Unlock()
			return
		}
		name := g.queue[0]
		g.queue = g.queue[1:]
		e := g.byName[name]
		todo := e.Missing()
		g.current, g.file, g.done, g.total = name, "", 0, 0
		for _, f := range todo {
			g.total += f.Size
		}
		g.mu.Unlock()

		err := g.fetchFiles(e, todo)
		if err == nil {
			err = g.prepareLoRAs(e)
		}
		g.mu.Lock()
		delete(g.waiting, name)
		g.current = ""
		if err != nil {
			g.fetchErr[name] = err.Error()
		}
		g.mu.Unlock()
		if err == nil && g.ctx.Err() == nil && !e.OnDemand() {
			if err := g.mgr.StartInstance(name); err != nil {
				log.Printf("[%s] failed to start: %v", name, err)
			}
		}
	}
}

func (g *ImageGen) fetchFiles(e config.ImageEntry, todo []config.ImageFile) error {
	inst := g.mgr.Get(e.Name)
	logf := func(s string) {
		if inst != nil {
			inst.AddLog(s)
		}
	}
	if len(todo) > 0 {
		log.Printf("[%s] downloading %d model file(s), %d MB", e.Name, len(todo), g.total>>20)
	}
	var done int64
	for _, f := range todo {
		g.mu.Lock()
		g.file = path.Base(f.Path)
		g.mu.Unlock()
		base := done
		err := g.download(f, hfcache.Progress{Log: logf, Every: 10 * time.Second, Bytes: func(n int64) {
			g.mu.Lock()
			g.done = base + n
			g.mu.Unlock()
		}})
		if err != nil {
			msg := "downloading " + path.Base(f.Path) + ": " + err.Error()
			if g.ctx.Err() != nil {
				msg = "download stopped: AI Hub is shutting down"
			}
			logf(msg)
			log.Printf("[%s] %s", e.Name, msg)
			return errors.New(msg)
		}
		done += f.Size
	}
	if len(todo) > 0 {
		log.Printf("[%s] model files downloaded", e.Name)
	}
	return nil
}

// prepareLoRAs readies the model's LoRA folder once its files are in.
func (g *ImageGen) prepareLoRAs(e config.ImageEntry) error {
	if e.LoraRoot() == "" || e.LoraReady() {
		return nil
	}
	logf := func(s string) {
		if inst := g.mgr.Get(e.Name); inst != nil {
			inst.AddLog(s)
		}
		log.Printf("[%s] %s", e.Name, s)
	}
	if err := e.StageLoRAs(logf); err != nil {
		msg := "preparing the LoRA folder " + e.LoraRoot() + ": " + err.Error()
		logf(msg)
		return errors.New(msg)
	}
	logf("LoRA folder " + e.LoraRoot() + " is ready")
	return nil
}

func (g *ImageGen) download(f config.ImageFile, pr hfcache.Progress) error {
	return FetchPinnedFile(g.ctx, f, pr)
}

// FetchPinnedFile fetches one file into the hub cache at its pinned commit,
// checks its size and SHA-256, and only then gives it its final name.
func FetchPinnedFile(ctx context.Context, f config.ImageFile, pr hfcache.Progress) error {
	if _, ok := f.LocalPath(); ok {
		return nil // another model fetched it
	}
	if err := config.ValidateRepo(f.Repo); err != nil {
		return err
	}
	dir := f.SnapshotDir(f.Rev)
	dest := filepath.Join(dir, filepath.FromSlash(f.Path))
	if !strings.HasPrefix(filepath.Clean(dest), filepath.Clean(dir)+string(os.PathSeparator)) {
		return fmt.Errorf("unsafe path %q", f.Path)
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	tmp := dest + ".incomplete"
	defer os.Remove(tmp)
	pr.Log(fmt.Sprintf("downloading %s from %s (%d MB)", path.Base(f.Path), f.Repo, f.Size>>20))
	u := hfcache.HfResolveBase + "/" + f.Repo + "/resolve/" + f.Rev + "/" + hfcache.FileURLPath(f.Path)
	if err := hfcache.DownloadToFile(ctx, u, tmp, pr); err != nil {
		return err
	}
	if err := checkFileHash(tmp, f.Size, f.SHA256); err != nil {
		return err
	}
	if err := os.Rename(tmp, dest); err != nil {
		return err
	}
	pr.Log("fetched " + path.Base(f.Path))
	return nil
}

func checkFileHash(p string, size int64, want string) error {
	fh, err := os.Open(p)
	if err != nil {
		return err
	}
	defer fh.Close()
	h := sha256.New()
	n, err := io.Copy(h, fh)
	if err != nil {
		return err
	}
	if n != size {
		return fmt.Errorf("got %d bytes, expected %d", n, size)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		return fmt.Errorf("the file is corrupt (SHA-256 %s, expected %s)", got, want)
	}
	return nil
}

// ImageStats is what an image reply records in its variant's stats.
type ImageStats struct {
	TotalMs int64    `json:"total_ms"`
	GenMs   int64    `json:"gen_ms,omitempty"`
	Width   int      `json:"w,omitempty"`
	Height  int      `json:"h,omitempty"`
	Steps   int      `json:"steps,omitempty"`
	Seed    int64    `json:"seed"`
	Refs    int      `json:"refs,omitempty"`
	LoRAs   []string `json:"loras,omitempty"` // "name strength" of each picked LoRA
}

// FitImageSize keeps an edit in the shape of the image being edited: about
// as many pixels as the chosen size, in the reference's aspect ratio.
func FitImageSize(ref []byte, area, align int) (int, int, bool) {
	c, _, err := image.DecodeConfig(bytes.NewReader(ref))
	if err != nil || c.Width <= 0 || c.Height <= 0 {
		return 0, 0, false
	}
	r := float64(c.Width) / float64(c.Height)
	side := func(v float64) int {
		n := int(math.Round(v/float64(align))) * align
		return max(enhancer.MinImageSide, min(enhancer.MaxImageSide, n))
	}
	w := math.Sqrt(float64(area) * r)
	return side(w), side(w / r), true
}

type sdJob struct {
	Status        string `json:"status"`
	QueuePosition int    `json:"queue_position"`
	Started       *int64 `json:"started"`
	Completed     *int64 `json:"completed"`
	Result        *struct {
		Images []struct {
			B64 string `json:"b64_json"`
		} `json:"images"`
	} `json:"result"`
	Error *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
	Preview *struct {
		Step  int    `json:"step"`
		Total int    `json:"total_steps"`
		B64   string `json:"b64_json"`
	} `json:"preview"`
}

var ErrImageJobGone = errors.New("the image model no longer has this job (did it restart?)")

// SdError extracts sd-server's message from a failed response: {"error":
// "..."}, {"error": "...", "message": "..."} or {"error": {"message": ...}}.
func SdError(resp *http.Response) string {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var e map[string]any
	if json.Unmarshal(b, &e) == nil {
		var parts []string
		switch v := e["error"].(type) {
		case string:
			parts = append(parts, v)
		case map[string]any:
			if m, ok := v["message"].(string); ok {
				parts = append(parts, m)
			}
		}
		if m, ok := e["message"].(string); ok && m != "" {
			parts = append(parts, m)
		}
		if len(parts) > 0 {
			return textx.TruncateRunes(strings.Join(parts, ": "), 400)
		}
	}
	if msg := strings.TrimSpace(string(b)); msg != "" {
		return textx.TruncateRunes(msg, 400)
	}
	return resp.Status
}

func (g *ImageGen) Submit(ctx context.Context, inst *supervisor.Instance, body map[string]any) (string, error) {
	name := inst.Conf.Name
	data, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, inst.BaseURL()+"/sdcpp/v1/img_gen", bytes.NewReader(data))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := g.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("couldn't reach %s: %w", name, err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		return "", fmt.Errorf("%s is busy: its queue is full. Try again in a moment", name)
	case resp.StatusCode != http.StatusAccepted && resp.StatusCode != http.StatusOK:
		return "", fmt.Errorf("%s refused the request: %s", name, SdError(resp))
	}
	var out struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil || out.ID == "" {
		return "", fmt.Errorf("%s sent an answer AI Hub can't read", name)
	}
	return out.ID, nil
}

func (g *ImageGen) Job(ctx context.Context, inst *supervisor.Instance, id string) (sdJob, error) {
	var j sdJob
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, inst.BaseURL()+"/sdcpp/v1/jobs/"+url.PathEscape(id), nil)
	if err != nil {
		return j, err
	}
	resp, err := g.http.Do(req)
	if err != nil {
		return j, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound, http.StatusGone:
		return j, ErrImageJobGone
	default:
		return j, errors.New(SdError(resp))
	}
	err = json.NewDecoder(io.LimitReader(resp.Body, 2*MaxGenImageBytes)).Decode(&j)
	return j, err
}

// CancelJob asks sd-server to drop a job the chat no longer waits for, so the
// GPU moves on to the next one.
func (g *ImageGen) CancelJob(inst *supervisor.Instance, id string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, inst.BaseURL()+"/sdcpp/v1/jobs/"+url.PathEscape(id)+"/cancel", nil)
	if err != nil {
		return
	}
	if resp, err := g.http.Do(req); err == nil {
		resp.Body.Close()
	}
}
