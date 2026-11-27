package app

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/fakes"
	"github.com/tokenetic-ai/ai-hub/internal/hfcache"
	"github.com/tokenetic-ai/ai-hub/internal/imagegen"
	"github.com/tokenetic-ai/ai-hub/internal/store"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
)

type imageRig struct {
	*chatAPIRig
	sd  *fakes.FakeSD            // the first image model's
	sds map[string]*fakes.FakeSD // by instance name
}

// newImageRig is a chat rig with running image models backed by fake
// sd-servers, next to the chat model "c". With no models it is the
// single-model form: one instance, image-gen, running FLUX.2 klein 4B.
func newImageRig(t *testing.T, models ...config.ImageModelConf) *imageRig {
	t.Helper()
	t.Setenv("HF_HUB_CACHE", filepath.Join(t.TempDir(), "hub"))
	rig := newChatAPIRig(t, func(w http.ResponseWriter, r *http.Request, body map[string]any) {
		if body["stream"] != true {
			fakes.TitleReply(w, "T")
			return
		}
		sse(w, delta("content", "ok"), finalChunk, "[DONE]")
	})
	old := imagegen.ImagePollEvery
	imagegen.ImagePollEvery = 5 * time.Millisecond
	t.Cleanup(func() { imagegen.ImagePollEvery = old })
	serve := func() (*fakes.FakeSD, int) {
		sd := fakes.NewFakeSD()
		up := httptest.NewServer(sd)
		t.Cleanup(up.Close)
		return sd, portOf(t, up.URL)
	}
	conf := config.ImageGenConf{Enabled: true, ServerBin: "/bin/true"}
	fakeSet := map[int]*fakes.FakeSD{}
	if len(models) == 0 {
		var sd *fakes.FakeSD
		sd, conf.Port = serve()
		fakeSet[conf.Port] = sd
	}
	for _, m := range models {
		sd, port := serve()
		m.Port = port
		fakeSet[port] = sd
		conf.Models = append(conf.Models, m)
	}
	ws := rig.ws
	ws.Cfg.Mu.Lock()
	ws.Cfg.ImageGeneration = conf
	ws.Cfg.Mu.Unlock()
	ir := &imageRig{chatAPIRig: rig, sds: map[string]*fakes.FakeSD{}}
	for i, e := range conf.Entries() {
		if err := ws.Mgr.AddInstance(e.InstanceConf()); err != nil {
			t.Fatal(err)
		}
		setState(ws.Mgr.Get(e.Name), supervisor.StateRunning)
		ir.sds[e.Name] = fakeSet[e.Port]
		fakeSet[e.Port].LoraDir = e.LoraRoot()
		for _, k := range e.BuiltinLoRAs() {
			writeFile(t, e.LoraPath(e.LoraID(k)), "lora")
		}
		if i == 0 {
			ir.sd = fakeSet[e.Port]
		}
	}
	ws.ImageGen = imagegen.NewImageGen(conf, ws.Mgr)
	t.Cleanup(ws.ImageGen.Close)
	ws.Chats.Images = ws.ImageGen
	return ir
}

func writeFile(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (ir *imageRig) imageChat(t *testing.T, params map[string]any) store.Chat {
	t.Helper()
	return ir.chatWith(t, config.ImageGenName, params)
}

func (ir *imageRig) chatWith(t *testing.T, instance string, params map[string]any) store.Chat {
	t.Helper()
	resp, b := ir.do(t, "POST", "/api/chats", map[string]any{"instance": instance, "params": params})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create chat: %d %s", resp.StatusCode, b)
	}
	var c store.Chat
	json.Unmarshal(b, &c)
	return c
}

func (ir *imageRig) send(t *testing.T, chatID, content string, atts ...map[string]any) {
	t.Helper()
	body := map[string]any{"content": content}
	if len(atts) > 0 {
		body["attachments"] = atts
	}
	if resp, b := ir.do(t, "POST", "/api/chats/"+chatID+"/messages", body); resp.StatusCode != http.StatusCreated {
		t.Fatalf("send: %d %s", resp.StatusCode, b)
	}
}

type sseEvent struct {
	name string
	data map[string]any
}

func readSSE(t *testing.T, resp *http.Response, until string) []sseEvent {
	t.Helper()
	var out []sseEvent
	var cur sseEvent
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	for sc.Scan() {
		line := sc.Text()
		if name, ok := strings.CutPrefix(line, "event: "); ok {
			cur = sseEvent{name: name}
		} else if data, ok := strings.CutPrefix(line, "data: "); ok {
			_ = json.Unmarshal([]byte(data), &cur.data)
			out = append(out, cur)
			if cur.name == until {
				break
			}
		}
	}
	return out
}

func sha(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// TestImageGenChangesOnlyThroughItsSection: the instance editor can't change
// image-gen; Settings' section and an import can, and a program that isn't
// on this machine is refused.
func TestImageGenChangesOnlyThroughItsSection(t *testing.T) {
	cfg := newTestConfig(t)
	sd := filepath.Join(t.TempDir(), "sd-server") // a program that is there
	if err := fakes.WriteExec(sd, "#!/bin/sh\n"); err != nil {
		t.Fatal(err)
	}
	section := "image_generation:\n  enabled: true\n  server_bin: " + sd + "\n"
	head := "server_bin: /bin/true\nallowed_hosts: [example.com]\n"
	cfg.ImageGeneration = config.ImageGenConf{Enabled: true, ServerBin: sd}
	os.WriteFile(cfg.Path, []byte(head+section), 0o640)
	ws := NewWebServer(supervisor.NewManager(cfg), cfg, hfcache.NewDownloadManager())
	t.Cleanup(ws.ImageGen.Close)
	for _, m := range []string{http.MethodPut, http.MethodDelete} {
		rr := httptest.NewRecorder()
		ws.ServeHTTP(rr, httptest.NewRequest(m, "/api/config/instances/image-gen", strings.NewReader(`{"name":"image-gen","model":"evil/x","port":9096,"gpu_ids":[0]}`)))
		if rr.Code != http.StatusConflict {
			t.Errorf("%s image-gen: %d %s", m, rr.Code, rr.Body)
		}
	}
	if rr := postImport(t, ws, head+section+"instances:\n  - {name: a, model: /m.gguf, port: 9090, gpu_ids: [0]}\n"); rr.Code != http.StatusOK {
		t.Fatalf("import with the same section: %d %s", rr.Code, rr.Body)
	}
	if ws.Mgr.Get(config.ImageGenName) == nil || ws.Mgr.Get("a") == nil {
		t.Error("an import must keep image-gen and add the new instance")
	}
	if rr := postImport(t, ws, head+"image_generation:\n  enabled: true\n  server_bin: /tmp/no-such-sd-server\n"); rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "no /tmp/no-such-sd-server") {
		t.Errorf("a program that isn't there: %d %s", rr.Code, rr.Body)
	}
	for name, in := range map[string]string{
		"lora folder":   head + section + "  lora_dir: " + t.TempDir() + "\n",
		"built-in lora": head + section + "  loras: [klein-anime]\n",
		"load":          head + section + "  load: on_demand\n",
		"dropped":       head,
	} {
		if rr := postImport(t, ws, in); rr.Code != http.StatusOK {
			t.Errorf("an import sets the section (%s): %d %s", name, rr.Code, rr.Body)
		}
	}
}

func TestChatMakesImages(t *testing.T) {
	ir := newImageRig(t)
	ir.sd.Hold = make(chan struct{})
	c := ir.imageChat(t, map[string]any{"size": "768x512", "seed": 7})
	ir.send(t, c.ID, "a red fox in snow, watercolor", imgAtt("ref.png", fakes.TinyPNG()))
	ev, err := http.Get(ir.srv.URL + "/api/chats/" + c.ID + "/events")
	if err != nil {
		t.Fatal(err)
	}
	defer ev.Body.Close()
	close(ir.sd.Hold)
	events := readSSE(t, ev, "done")
	var phases []string
	var preview string
	for _, e := range events {
		if e.name == "status" || e.name == "snapshot" {
			s, _ := e.data["text"].(string)
			if s == "" {
				s, _ = e.data["status"].(string)
			}
			phases = append(phases, s)
			if p, _ := e.data["preview"].(string); p != "" {
				preview = p
			}
		}
	}
	if !slices.Contains(phases, "Step 1 of 2") || !slices.Contains(phases, "Decoding the image") || !strings.HasPrefix(preview, "data:image/png;base64,") {
		t.Errorf("progress events: %q, preview %.40q", phases, preview)
	}
	done := events[len(events)-1]
	if done.name != "done" || done.data["status"] != store.VariantDone || len(done.data["images"].([]any)) != 1 {
		t.Fatalf("done event: %+v", done)
	}

	v := ir.waitReply(t, c.ID)
	if len(v.Images) != 1 || v.Images[0].Mime != "image/png" || v.Images[0].Name != "flux2-klein-4b-7.png" || v.Content != "" {
		t.Fatalf("reply: %+v", v)
	}
	var st imagegen.ImageStats
	json.Unmarshal(v.Stats, &st)
	// An edit keeps the reference's shape (square here) at about the chosen
	// size's pixel count: 768x512 is 393216 pixels, so 624x624.
	if st.Width != 624 || st.Height != 624 || st.Seed != 7 || st.Steps != 4 || st.Refs != 1 || st.GenMs != 3000 {
		t.Errorf("stats: %+v", st)
	}
	bodies, _ := ir.sd.Snapshot()
	b := bodies[0]
	sp := b["sample_params"].(map[string]any)
	refs, _ := b["ref_images"].([]any)
	if b["prompt"] != "a red fox in snow, watercolor" || b["width"] != 624.0 || b["height"] != 624.0 || b["seed"] != 7.0 ||
		sp["sample_steps"] != 4.0 || sp["sample_method"] != "euler" || sp["guidance"].(map[string]any)["txt_cfg"] != 1.0 ||
		len(refs) != 1 || !strings.HasPrefix(refs[0].(string), "data:image/png;base64,") || b["preview"] != "proj" {
		t.Errorf("sd-server got: %v", b)
	}

	resp, img := ir.do(t, "GET", "/api/attachments/"+v.Images[0].ID, nil)
	if resp.Header.Get("Content-Type") != "image/png" || !bytes.Equal(img, fakes.TinyPNG()) || !strings.Contains(resp.Header.Get("Content-Security-Policy"), "sandbox") {
		t.Errorf("image download: %s %q", resp.Header, img)
	}
	if d := ir.detail(t, c.ID); d.Chat.Title != "a red fox in snow, watercolor" {
		t.Errorf("an image chat keeps the title made from the prompt, got %q", d.Chat.Title)
	}

	d := ir.detail(t, c.ID)
	reply := d.Messages[1]
	if resp, b := ir.do(t, "POST", "/api/chats/"+c.ID+"/messages/"+reply.ID+"/regenerate", map[string]any{}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("regenerate: %d %s", resp.StatusCode, b)
	}
	ir.waitReply(t, c.ID)
	reply = ir.detail(t, c.ID).Messages[1]
	if len(reply.Variants) != 2 || len(reply.Variants[0].Images) != 1 || len(reply.Variants[1].Images) != 1 ||
		reply.Variants[0].Images[0].ID == reply.Variants[1].Images[0].ID || len(d.Messages[0].Attachments) != 1 {
		t.Errorf("each version keeps its own image: %+v", reply.Variants)
	}

	// A chat model asked about it next sees a note in place of the picture.
	if resp, b := ir.do(t, "POST", "/api/chats/"+c.ID+"/messages", map[string]any{"content": "write a caption", "instance": "c"}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("send to the chat model: %d %s", resp.StatusCode, b)
	}
	ir.waitReply(t, c.ID)
	ir.chatAPIRig.mu.Lock()
	msgs := ir.bodies[len(ir.bodies)-1]["messages"].([]any)
	ir.chatAPIRig.mu.Unlock()
	if len(msgs) != 3 || msgs[1].(map[string]any)["content"] != store.ImageReplyNote {
		t.Errorf("history sent to the chat model: %v", msgs)
	}
}

func TestChatImagePicksASeedPerVersion(t *testing.T) {
	ir := newImageRig(t)
	c := ir.imageChat(t, map[string]any{"size": "1344x768"})
	ir.send(t, c.ID, "a lighthouse")
	v := ir.waitReply(t, c.ID)
	var st imagegen.ImageStats
	json.Unmarshal(v.Stats, &st)
	bodies, _ := ir.sd.Snapshot()
	if bodies[0]["seed"] != float64(st.Seed) || st.Seed < 0 || bodies[0]["width"] != 1344.0 || bodies[0]["height"] != 768.0 {
		t.Errorf("seed %v / stats %+v", bodies[0]["seed"], st)
	}
}

func TestChatImageStopCancelsTheJob(t *testing.T) {
	ir := newImageRig(t)
	ir.sd.Outcome = "hang"
	c := ir.imageChat(t, map[string]any{})
	ir.send(t, c.ID, "a slow one")
	fakes.WaitFor(t, 5*time.Second, "the job to start", func() bool {
		ir.sd.Mu.Lock()
		defer ir.sd.Mu.Unlock()
		return ir.sd.Polls["job_1"] > 2
	})
	if resp, b := ir.do(t, "POST", "/api/chats/"+c.ID+"/stop", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("stop: %d %s", resp.StatusCode, b)
	}
	if v := ir.waitReply(t, c.ID); v.Status != store.VariantStopped || len(v.Images) != 0 {
		t.Errorf("stopped reply: %+v", v)
	}
	if _, cancels := ir.sd.Snapshot(); !slices.Equal(cancels, []string{"job_1"}) {
		t.Errorf("sd-server cancels: %v", cancels)
	}
}

func TestChatImageFailures(t *testing.T) {
	ir := newImageRig(t)
	ir.sd.Outcome = "failed"
	c := ir.imageChat(t, map[string]any{})
	ir.send(t, c.ID, "too big")
	if v := ir.waitReply(t, c.ID); v.Status != store.VariantError || !strings.Contains(v.Error, "out of memory") {
		t.Errorf("failed job: %+v", v)
	}
	ir.send(t, c.ID, "", imgAtt("a.png", fakes.TinyPNG()))
	if v := ir.waitReply(t, c.ID); v.Status != store.VariantError || !strings.Contains(v.Error, "Describe the image") {
		t.Errorf("image without a prompt: %+v", v)
	}
	ir.send(t, c.ID, "use this", map[string]any{"kind": "file", "name": "notes.txt", "mime": "text/plain", "data": base64.StdEncoding.EncodeToString([]byte("hi"))})
	if v := ir.waitReply(t, c.ID); v.Status != store.VariantError || !strings.Contains(v.Error, "can't read notes.txt") {
		t.Errorf("text file sent to image-gen: %+v", v)
	}
	if bodies, _ := ir.sd.Snapshot(); len(bodies) != 1 {
		t.Errorf("requests that can't work must not reach sd-server: %d", len(bodies))
	}
}

func TestV1ImagesProxiesToImageGen(t *testing.T) {
	ir := newImageRig(t)
	resp, b := ir.do(t, "POST", "/v1/images/generations", map[string]any{"model": config.ImageGenName, "prompt": "a cat", "size": "512x512"})
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(b), "b64_json") {
		t.Fatalf("generations: %d %s", resp.StatusCode, b)
	}
	ir.sd.Mu.Lock()
	got := ir.sd.Openai[0]
	ir.sd.Mu.Unlock()
	if !reflect.DeepEqual(got, map[string]any{"prompt": "a cat", "size": "512x512"}) {
		t.Errorf("sd-server got %v", got)
	}
	if resp, _ := ir.do(t, "POST", "/v1/images/generations", map[string]any{"model": "c", "prompt": "x"}); resp.StatusCode != http.StatusNotFound {
		t.Errorf("a chat model as image model: %d", resp.StatusCode)
	}
	if resp, _ := ir.do(t, "POST", "/v1/chat/completions", map[string]any{"model": config.ImageGenName, "messages": []any{}}); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("chat completions sent to image-gen: %d", resp.StatusCode)
	}
	setState(ir.ws.Mgr.Get(config.ImageGenName), supervisor.StateStopped)
	if resp, _ := ir.do(t, "POST", "/v1/images/generations", map[string]any{"prompt": "x"}); resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("stopped image-gen: %d", resp.StatusCode)
	}
}

func widePNG(w, h int) []byte {
	var b bytes.Buffer
	_ = png.Encode(&b, image.NewRGBA(image.Rect(0, 0, w, h)))
	return b.Bytes()
}

func TestChatImageModelsFollowTheirPresets(t *testing.T) {
	ir := newImageRig(t, config.ImageModelConf{Model: "z-image-turbo"}, config.ImageModelConf{Model: "qwen-image-edit-2511"}, config.ImageModelConf{Model: "qwen-image-2.1-turbo"})

	z := ir.chatWith(t, "z-image-turbo", map[string]any{})
	ir.send(t, z.ID, "make it blue", imgAtt("a.png", fakes.TinyPNG()))
	if v := ir.waitReply(t, z.ID); v.Status != store.VariantError || !strings.Contains(v.Error, "can't edit") {
		t.Errorf("Z-Image with a picture: %+v", v)
	}
	ir.send(t, z.ID, "a blue door")
	if v := ir.waitReply(t, z.ID); v.Status != store.VariantDone || v.Images[0].Name != "z-image-turbo-"+strings.TrimPrefix(v.Images[0].Name, "z-image-turbo-") {
		t.Errorf("Z-Image text to image: %+v", v)
	}
	zb, _ := ir.sds["z-image-turbo"].Snapshot()
	if len(zb) != 1 || zb[0]["sample_params"].(map[string]any)["sample_steps"] != 8.0 || zb[0]["ref_images"] != nil || zb[0]["lora"] != nil {
		t.Errorf("Z-Image request: %v", zb)
	}

	q := ir.chatWith(t, "qwen-image-edit-2511", map[string]any{})
	ir.send(t, q.ID, "a cat")
	if v := ir.waitReply(t, q.ID); v.Status != store.VariantError || !strings.Contains(v.Error, "edits images") {
		t.Errorf("Qwen edit without a picture: %+v", v)
	}
	ir.send(t, q.ID, "make it night", imgAtt("wide.png", widePNG(200, 100)))
	if v := ir.waitReply(t, q.ID); v.Status != store.VariantDone {
		t.Fatalf("Qwen edit: %+v", v)
	}
	qb, _ := ir.sds["qwen-image-edit-2511"].Snapshot()
	b := qb[0]
	sp := b["sample_params"].(map[string]any)
	if !reflect.DeepEqual(b["lora"], []any{map[string]any{"path": "ai-hub/qwen-image-edit-2511/qwen-edit-lightning.safetensors", "multiplier": 1.0}}) ||
		sp["flow_shift"] != 3.0 || sp["sample_steps"] != 4.0 || sp["guidance"].(map[string]any)["txt_cfg"] != 1.0 {
		t.Errorf("Qwen edit request: %v", b)
	}
	// A 2:1 picture edited at the default 1024x1024 worth of pixels.
	if b["width"] != 1456.0 || b["height"] != 720.0 {
		t.Errorf("edit size %vx%v, want 1456x720", b["width"], b["height"])
	}

	tq := ir.chatWith(t, "qwen-image-2.1-turbo", map[string]any{"size": "1152x896"})
	ir.send(t, tq.ID, "a poster that says hello")
	if v := ir.waitReply(t, tq.ID); v.Status != store.VariantDone {
		t.Fatalf("Qwen turbo: %+v", v)
	}
	tb, _ := ir.sds["qwen-image-2.1-turbo"].Snapshot()
	if s, _ := tb[0]["sample_params"].(map[string]any)["custom_sigmas"].([]any); len(s) != 9 || tb[0]["width"] != 1152.0 || tb[0]["lora"] != nil {
		t.Errorf("Qwen turbo request: %v", tb[0])
	}
}

func TestV1ImagesPicksTheModel(t *testing.T) {
	ir := newImageRig(t, config.ImageModelConf{Model: "flux3-klein"}, config.ImageModelConf{Name: "fast", Model: "z-image-turbo"})
	for model, want := range map[string]string{"": "flux3-klein", "fast": "fast", "z-image-turbo": "fast", "flux3-klein": "flux3-klein"} {
		before := map[string]int{}
		for n, sd := range ir.sds {
			sd.Mu.Lock()
			before[n] = len(sd.Openai)
			sd.Mu.Unlock()
		}
		if resp, b := ir.do(t, "POST", "/v1/images/generations", map[string]any{"model": model, "prompt": "x"}); resp.StatusCode != http.StatusOK {
			t.Fatalf("model %q: %d %s", model, resp.StatusCode, b)
		}
		sd := ir.sds[want]
		sd.Mu.Lock()
		n := len(sd.Openai)
		sd.Mu.Unlock()
		if n != before[want]+1 {
			t.Errorf("model %q didn't reach %s", model, want)
		}
	}
	if resp, b := ir.do(t, "POST", "/v1/images/generations", map[string]any{"model": "sdxl", "prompt": "x"}); resp.StatusCode != http.StatusNotFound || !strings.Contains(string(b), "flux3-klein, fast") {
		t.Errorf("unknown model: %d %s", resp.StatusCode, b)
	}
}
