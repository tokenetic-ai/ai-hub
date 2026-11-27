package openaiapi

import (
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	ImageFileTTL      = time.Hour // as long as OpenAI keeps its image URLs
	MaxImageFileBytes = 256 << 20
)

// isOpenAIImageModel is true for the image model names OpenAI clients send
// by default; they get the first image model.
func isOpenAIImageModel(m string) bool {
	m = strings.ToLower(m)
	return strings.HasPrefix(m, "dall-e") || strings.HasPrefix(m, "gpt-image") || strings.HasPrefix(m, "chatgpt-image")
}

// imageReply is how the caller wants the pictures back.
type imageReply struct {
	format string // "url", "b64_json", or "" for both
	stream bool
	edit   bool
	size   string
}

func checkImageFormat(f string) *apiError {
	if f != "" && f != "url" && f != "b64_json" {
		return &apiError{status: http.StatusBadRequest, param: "response_format", msg: "response_format must be url or b64_json"}
	}
	return nil
}

// takeImageOpts removes what only OpenAI's own models take (sd-server applies
// each model's own defaults) and returns how to answer.
func takeImageOpts(req map[string]any) (imageReply, *apiError) {
	var o imageReply
	if v, ok := req["response_format"]; ok && v != nil {
		o.format, _ = v.(string)
		if o.format == "" {
			o.format = "?"
		}
	}
	if err := checkImageFormat(o.format); err != nil {
		return o, err
	}
	o.stream, _ = req["stream"].(bool)
	if svg, _ := req["svg"].(bool); svg {
		return o, &apiError{status: http.StatusBadRequest, param: "svg", msg: "SVG output isn't supported: the image models make pictures (PNG, JPEG, WebP)"}
	}
	if f, ok := req["frame_count"].(float64); ok && f > 1 {
		return o, &apiError{status: http.StatusBadRequest, param: "frame_count", msg: "animated images aren't supported: the image models make one frame"}
	}
	if s, ok := req["size"].(string); ok {
		if s == "" || s == "auto" {
			delete(req, "size")
		} else {
			o.size = s
		}
	}
	for _, k := range []string{"response_format", "stream", "partial_images", "quality", "style", "background", "moderation", "user", "input_fidelity",
		"complexity", "frame_count", "frame_duration_ms", "svg", "safety_identifier", "markup"} {
		delete(req, k)
	}
	return o, nil
}

// VariationPrompt asks an editing model for what OpenAI's variations make.
const VariationPrompt = "Make a variation of this picture: the same subject, style and composition, with small natural differences."

func orNone(s []string) string {
	if len(s) == 0 {
		return "none"
	}
	return strings.Join(s, ", ")
}

func imageExt(mime string) string {
	switch mime {
	case "image/png":
		return ".png"
	case "image/jpeg":
		return ".jpg"
	case "image/webp":
		return ".webp"
	}
	return ""
}

var zeroImageUsage = map[string]any{"input_tokens": 0, "output_tokens": 0, "total_tokens": 0,
	"input_tokens_details": map[string]int{"text_tokens": 0, "image_tokens": 0}}

// blobCache keeps files in memory for a while, at most max bytes, dropping
// the oldest first.
type blobCache struct {
	mu    sync.Mutex
	max   int
	ttl   time.Duration
	size  int
	items map[string]*blobItem
	order []string // oldest first
}

type blobItem struct {
	data    []byte
	mime    string
	expires time.Time
}

func NewBlobCache(max int, ttl time.Duration) *blobCache {
	return &blobCache{max: max, ttl: ttl, items: map[string]*blobItem{}}
}

func (c *blobCache) put(id string, data []byte, mime string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if old, ok := c.items[id]; ok {
		c.size -= len(old.data)
	} else {
		c.order = append(c.order, id)
	}
	c.items[id] = &blobItem{data: data, mime: mime, expires: time.Now().Add(c.ttl)}
	c.size += len(data)
	c.evictLocked(time.Now())
}

func (c *blobCache) get(id string) (*blobItem, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.evictLocked(time.Now())
	it, ok := c.items[id]
	return it, ok
}

func (c *blobCache) evictLocked(now time.Time) {
	for len(c.order) > 0 {
		id := c.order[0]
		it := c.items[id]
		if it != nil && c.size <= c.max && now.Before(it.expires) {
			return
		}
		c.order = c.order[1:]
		if it != nil {
			delete(c.items, id)
			c.size -= len(it.data)
		}
	}
}
