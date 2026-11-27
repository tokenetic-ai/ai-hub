package imagegen

import (
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
)

// LoRAs for the image models. sd-server reads them from one folder per model
// (--lora-model-dir) and takes a LoRA only by its path inside that folder,
// extension included; a file whose real path is outside the folder (a
// symlink into the hub cache's blobs/, say) is skipped. So each model gets a
// LoRA folder: the user's lora_dir, where their own files go, or a folder
// next to the hub cache. Built-in LoRAs, pinned like the models' files, are
// downloaded to the hub cache and linked into the folder's ai-hub/
// subfolder.

const (
	loraListMaxAge = 3 * time.Second
)

// loraList is the model's LoRAs for /api/status, cached briefly: every open
// browser polls the status.
func (g *ImageGen) loraList(e config.ImageEntry) []config.LoraChoice {
	g.lmu.Lock()
	defer g.lmu.Unlock()
	if c, ok := g.loras[e.Name]; ok && time.Since(c.at) < loraListMaxAge {
		return c.list
	}
	list := e.LoraChoices()
	if list == nil {
		list = []config.LoraChoice{}
	}
	g.loras[e.Name] = cachedLoRAs{at: time.Now(), list: list}
	return list
}

type cachedLoRAs struct {
	at   time.Time
	list []config.LoraChoice
}
