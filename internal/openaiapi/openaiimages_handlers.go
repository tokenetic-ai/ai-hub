package openaiapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/httpx"
	"github.com/tokenetic-ai/ai-hub/internal/imagegen"
	"github.com/tokenetic-ai/ai-hub/internal/llm"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
)

// v1ImageModel picks the image model a /v1 request names by instance or
// preset; OpenAI's names, or none, pick the first one the key may use (for
// an edit, the first of those that edits).
func (ws *V1API) v1ImageModel(ctx context.Context, name string, edit bool) (config.ImageEntry, *supervisor.Instance, *apiError) {
	if ws.ImageGen == nil {
		return config.ImageEntry{}, nil, apiErrf(http.StatusNotFound, "model_not_found", "image generation is off; an admin turns it on in Settings, Add-ons, Image generation")
	}
	var allowed []config.ImageEntry
	for _, x := range ws.ImageGen.Models {
		if keyAllows(ctx, x.Name) {
			allowed = append(allowed, x)
		}
	}
	e, ok := ws.ImageGen.Pick(name)
	if name == "" || (!ok && isOpenAIImageModel(name)) {
		if len(allowed) == 0 {
			if name == "" {
				name = "dall-e-2"
			}
			return config.ImageEntry{}, nil, noAccess(name)
		}
		e, ok = allowed[0], true
		if edit {
			for _, x := range allowed {
				if x.Preset.Edit != config.EditNone {
					e = x
					break
				}
			}
		}
	}
	if (ok && !keyAllows(ctx, e.Name)) || (!ok && keyRestricted(ctx)) {
		return config.ImageEntry{}, nil, noAccess(name)
	}
	if !ok {
		return config.ImageEntry{}, nil, &apiError{status: http.StatusNotFound, code: "model_not_found", param: "model",
			msg: fmt.Sprintf("model not found: %s (image models: %s)", name, strings.Join(ws.ImageGen.Names(), ", "))}
	}
	inst := ws.Mgr.Get(e.Name)
	if inst == nil {
		return config.ImageEntry{}, nil, apiErrf(http.StatusNotFound, "model_not_found", "%s doesn't exist", e.Name)
	}
	if !ws.Mgr.Sched.Usable(inst) {
		return config.ImageEntry{}, nil, apiErrf(http.StatusServiceUnavailable, "model_not_ready", "%s is %s, not running", e.Name, inst.State())
	}
	return e, inst, nil
}

// handleV1Images is OpenAI's image generation, forwarded to the image model's
// own /v1/images/generations. The manager adds its LoRAs (v1LoRAs), and
// "lora": [{"path", "multiplier"}] picks more, by id or name as /api/status
// lists them.
func (ws *V1API) handleV1Images(w http.ResponseWriter, r *http.Request) {
	if !allowMethods(w, r, http.MethodPost) {
		return
	}
	body, aerr := readAPIBody(w, r, httpx.MaxJSONBody)
	if aerr != nil {
		aerr.write(w)
		return
	}
	var req map[string]any
	if err := json.Unmarshal(body, &req); err != nil || req == nil {
		WriteAPIError(w, http.StatusBadRequest, "", "", "We could not parse the JSON body of your request")
		return
	}
	m, _ := req["model"].(string)
	e, inst, aerr := ws.v1ImageModel(r.Context(), m, false)
	if aerr != nil {
		aerr.write(w)
		return
	}
	noteModel(r.Context(), e.Name)
	o, aerr := takeImageOpts(req)
	if aerr != nil {
		aerr.write(w)
		return
	}
	delete(req, "model")
	if err := e.V1LoRAs(req); err != nil {
		WriteAPIError(w, http.StatusBadRequest, "", "", e.Name+": "+err.Error())
		return
	}
	data, _ := json.Marshal(req)
	// An on-request image model loads here (sleeping, it was Usable).
	release, aerr := ws.holdModel(w, r, inst, "")
	if aerr != nil {
		aerr.write(w)
		return
	}
	defer release()
	up, err := http.NewRequestWithContext(r.Context(), http.MethodPost, inst.BaseURL()+"/v1/images/generations", bytes.NewReader(data))
	if err != nil {
		WriteAPIError(w, http.StatusInternalServerError, "", "", err.Error())
		return
	}
	up.Header.Set("Content-Type", "application/json")
	ws.relayImages(w, r, e, up, o)
}

// handleV1ImageEdits is OpenAI's image edit (multipart: image[] or image,
// mask, prompt...), forwarded to sd-server's /v1/images/edits with the
// prompt's LoRAs checked like a generation's.
func (ws *V1API) handleV1ImageEdits(w http.ResponseWriter, r *http.Request) {
	ws.imageEdit(w, r, "")
}

// handleV1ImageVariations is OpenAI's image variations (multipart: image, n,
// size, response_format), made by an image model that edits.
func (ws *V1API) handleV1ImageVariations(w http.ResponseWriter, r *http.Request) {
	ws.imageEdit(w, r, VariationPrompt)
}

// imageEdit answers an edit; a variation brings its own prompt.
func (ws *V1API) imageEdit(w http.ResponseWriter, r *http.Request, fixedPrompt string) {
	if !allowMethods(w, r, http.MethodPost) {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, MaxAPIBody)
	if err := r.ParseMultipartForm(16 << 20); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			WriteAPIError(w, http.StatusRequestEntityTooLarge, "request_too_large", "", fmt.Sprintf("the request is over %d MB", MaxAPIBody>>20))
			return
		}
		WriteAPIError(w, http.StatusBadRequest, "", "", "send the edit as multipart/form-data with the picture in image[] (or image), like OpenAI's images.edit: "+err.Error())
		return
	}
	defer r.MultipartForm.RemoveAll()
	e, inst, aerr := ws.v1ImageModel(r.Context(), r.FormValue("model"), true)
	if aerr != nil {
		aerr.write(w)
		return
	}
	noteModel(r.Context(), e.Name)
	if e.Preset.Edit == config.EditNone {
		var editors []string
		for _, x := range ws.ImageGen.Models {
			if x.Preset.Edit != config.EditNone && keyAllows(r.Context(), x.Name) {
				editors = append(editors, x.Name)
			}
		}
		WriteAPIError(w, http.StatusBadRequest, "model_not_supported", "model", fmt.Sprintf("%s (%s) makes images from a description only and can't edit; image models that edit: %s", e.Name, e.Preset.Label, orNone(editors)))
		return
	}
	files := append(r.MultipartForm.File["image[]"], r.MultipartForm.File["image"]...)
	if len(files) == 0 {
		WriteAPIError(w, http.StatusBadRequest, "", "image", "image is required: the picture to edit, in image[] or image")
		return
	}
	if n := e.Preset.MaxRefs; n > 0 && len(files) > n {
		WriteAPIError(w, http.StatusBadRequest, "", "image", fmt.Sprintf("%s edits at most %d pictures at once", e.Name, n))
		return
	}
	prompt := r.FormValue("prompt")
	if fixedPrompt != "" {
		prompt = fixedPrompt
	}
	if r.FormValue("svg") == "true" {
		WriteAPIError(w, http.StatusBadRequest, "", "svg", "SVG output isn't supported: the image models make pictures (PNG, JPEG, WebP)")
		return
	}
	if strings.TrimSpace(prompt) == "" {
		WriteAPIError(w, http.StatusBadRequest, "", "prompt", "prompt is required: what to change")
		return
	}
	req := map[string]any{"prompt": prompt}
	if l := r.FormValue("lora"); l != "" {
		var v any
		if err := json.Unmarshal([]byte(l), &v); err != nil {
			WriteAPIError(w, http.StatusBadRequest, "", "lora", `lora must be JSON like [{"path": "z-pixel-art", "multiplier": 0.8}]`)
			return
		}
		req["lora"] = v
	}
	if err := e.V1LoRAs(req); err != nil {
		WriteAPIError(w, http.StatusBadRequest, "", "", e.Name+": "+err.Error())
		return
	}
	o := imageReply{format: r.FormValue("response_format"), stream: r.FormValue("stream") == "true", edit: true}
	if aerr := checkImageFormat(o.format); aerr != nil {
		aerr.write(w)
		return
	}
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("prompt", req["prompt"].(string))
	for _, k := range []string{"n", "output_format", "output_compression"} {
		if v := r.FormValue(k); v != "" {
			_ = mw.WriteField(k, v)
		}
	}
	if s := r.FormValue("size"); s != "" && s != "auto" {
		_ = mw.WriteField("size", s)
		o.size = s
	}
	add := func(field string, fh *multipart.FileHeader) *apiError {
		f, err := fh.Open()
		if err != nil {
			return apiErrf(http.StatusBadRequest, "", "reading %s: %v", field, err)
		}
		defer f.Close()
		data, err := io.ReadAll(f)
		if err != nil {
			return apiErrf(http.StatusBadRequest, "", "reading %s: %v", field, err)
		}
		mime := http.DetectContentType(data)
		ext := imageExt(mime)
		if ext == "" {
			return &apiError{status: http.StatusBadRequest, param: field, msg: fmt.Sprintf("%s must be a PNG, JPEG or WebP picture", strings.TrimSuffix(field, "[]"))}
		}
		part, err := mw.CreatePart(textproto.MIMEHeader{
			"Content-Disposition": {fmt.Sprintf(`form-data; name=%q; filename=%q`, field, strings.TrimSuffix(field, "[]")+ext)},
			"Content-Type":        {mime},
		})
		if err != nil {
			return apiErrf(http.StatusInternalServerError, "", "%v", err)
		}
		_, _ = part.Write(data)
		return nil
	}
	for _, fh := range files {
		if aerr := add("image[]", fh); aerr != nil {
			aerr.write(w)
			return
		}
	}
	if masks := r.MultipartForm.File["mask"]; len(masks) > 0 {
		if aerr := add("mask", masks[0]); aerr != nil {
			aerr.write(w)
			return
		}
	}
	_ = mw.Close()
	release, aerr := ws.holdModel(w, r, inst, "")
	if aerr != nil {
		aerr.write(w)
		return
	}
	defer release()
	up, err := http.NewRequestWithContext(r.Context(), http.MethodPost, inst.BaseURL()+"/v1/images/edits", &buf)
	if err != nil {
		WriteAPIError(w, http.StatusInternalServerError, "", "", err.Error())
		return
	}
	up.Header.Set("Content-Type", mw.FormDataContentType())
	ws.relayImages(w, r, e, up, o)
}

// relayImages sends up to sd-server and answers in OpenAI's shape: each
// picture as b64_json, as a URL served for an hour, or (when the caller
// didn't say) both, so clients reading either field work. With "stream"
// the pictures come as image_generation.completed (image_edit.completed)
// events.
func (ws *V1API) relayImages(w http.ResponseWriter, r *http.Request, e config.ImageEntry, up *http.Request, o imageReply) {
	name := e.Name
	// The model's own wait (20 minutes for Qwen-Image-Edit), as in the chat.
	resp, err := llm.ClientWithTimeout(e.Wait).Do(up)
	if err != nil {
		var ue *url.Error
		switch {
		case r.Context().Err() != nil:
		case errors.As(err, &ue) && ue.Timeout():
			WriteAPIError(w, http.StatusGatewayTimeout, "", "", fmt.Sprintf("%s didn't finish the picture within %s (its timeout in image_generation)", name, e.Wait))
		default:
			WriteAPIError(w, http.StatusBadGateway, "", "", "proxying to "+name+": "+err.Error())
		}
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		status := resp.StatusCode
		if status >= 500 {
			status = http.StatusBadGateway
		}
		WriteAPIError(w, status, "", "", name+": "+imagegen.SdError(resp))
		return
	}
	var out struct {
		Created int64 `json:"created"`
		Data    []struct {
			B64     string `json:"b64_json"`
			Revised string `json:"revised_prompt"`
		} `json:"data"`
		OutputFormat string `json:"output_format"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4*MaxAPIBody)).Decode(&out); err != nil {
		WriteAPIError(w, http.StatusBadGateway, "", "", name+" sent an answer AI Hub can't read")
		return
	}
	if out.Created == 0 {
		out.Created = time.Now().Unix()
	}
	items := make([]map[string]any, 0, len(out.Data))
	for _, d := range out.Data {
		data, err := base64.StdEncoding.DecodeString(d.B64)
		mime := http.DetectContentType(data)
		if err != nil || len(data) == 0 || imageExt(mime) == "" {
			WriteAPIError(w, http.StatusBadGateway, "", "", name+" sent an image AI Hub can't read")
			return
		}
		if out.OutputFormat == "" {
			out.OutputFormat = strings.TrimPrefix(mime, "image/")
		}
		item := map[string]any{}
		if o.format != "url" || o.stream {
			item["b64_json"] = d.B64
		}
		if o.format != "b64_json" && !o.stream {
			item["url"] = ws.imageURL(r, data, mime)
		}
		if d.Revised != "" {
			item["revised_prompt"] = d.Revised
		}
		items = append(items, item)
	}
	if !o.stream {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"created": out.Created, "data": items, "output_format": out.OutputFormat, "usage": zeroImageUsage})
		return
	}
	typ, size := "image_generation.completed", o.size
	if o.edit {
		typ = "image_edit.completed"
	}
	if size == "" {
		size = "auto"
	}
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	for _, it := range items {
		ev, _ := json.Marshal(map[string]any{"type": typ, "b64_json": it["b64_json"], "created_at": out.Created, "size": size,
			"quality": "auto", "background": "auto", "output_format": out.OutputFormat, "usage": zeroImageUsage})
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", typ, ev)
	}
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

// imageURL keeps a picture for an hour and returns where to fetch it. The
// link is unguessable, so like OpenAI's it needs no API key.
func (ws *V1API) imageURL(r *http.Request, data []byte, mime string) string {
	id := "img_" + randHex(16) + imageExt(mime)
	ws.ImageFiles.put(id, data, mime)
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	return scheme + "://" + r.Host + "/v1/images/files/" + id
}

func (ws *V1API) handleV1ImageFile(w http.ResponseWriter, r *http.Request) {
	if !allowMethods(w, r, http.MethodGet, http.MethodHead) {
		return
	}
	it, ok := ws.ImageFiles.get(strings.TrimPrefix(r.URL.Path, "/v1/images/files/"))
	if !ok {
		WriteAPIError(w, http.StatusNotFound, "", "", "this image has expired (pictures are kept for an hour) or never existed")
		return
	}
	h := w.Header()
	h.Set("Content-Type", it.mime)
	h.Set("Content-Length", strconv.Itoa(len(it.data)))
	h.Set("Cache-Control", "private, max-age=3600")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "default-src 'none'; sandbox")
	if r.Method == http.MethodGet {
		_, _ = w.Write(it.data)
	}
}
