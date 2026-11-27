package chat

import (
	"fmt"
	"log"
	"strings"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/llm"
	"github.com/tokenetic-ai/ai-hub/internal/store"
	"github.com/tokenetic-ai/ai-hub/internal/tools"
)

// Pictures a tool returns (an MCP server's screenshot, a chart) are stored
// with the reply, shown in the call's card, and given to the model as image
// parts of the tool message when it can see; otherwise the image reader
// describes them in the result, or the result says one wasn't shown.

func hasToolImages(hist []store.HistoryTurn) bool {
	for _, h := range hist {
		if len(h.ToolImages) > 0 {
			return true
		}
	}
	return false
}

// toolImages stores a call's pictures with the reply and decides how the
// model gets them: to is imagesToModel when it sees them as image parts,
// else text (for after the result) describes or mentions them.
func (r *replyRun) toolImages(tool tools.ChatTool, imgs []tools.ToolImage) (out []store.ToolCallImage, to, text string) {
	for i, im := range imgs {
		ext := ".png"
		if im.Mime == "image/jpeg" {
			ext = ".jpg"
		}
		a, err := r.cs.Store.AddToolImage(r.g.t, fmt.Sprintf("%s-%d%s", tool.Name, i+1, ext), im.Mime, im.Data)
		if err != nil {
			log.Printf("chat %s: saving a picture from %s: %v", r.g.t.ChatID, tool.Name, err)
			continue
		}
		out = append(out, store.ToolCallImage{ID: a.ID, Mime: im.Mime})
	}
	if len(out) == 0 {
		return nil, "", "\n\n[the tool returned a picture that couldn't be saved, so it isn't shown]"
	}
	// A cloud model gets no pictures inside a tool message: the OpenAI
	// form has no place for them.
	if props, err := r.inst.Props(r.ctx); err == nil && props.Vision && r.inst.Remote == nil {
		return out, store.ImagesToModel, ""
	}
	if r.cs.Reader == nil {
		if len(out) == 1 {
			return out, "", "\n\n[image from the tool, not shown]"
		}
		return out, "", fmt.Sprintf("\n\n[%d images from the tool, not shown]", len(out))
	}
	r.g.setStatus(fmt.Sprintf("%s is reading the picture from %s", config.ReaderName, tool.Name))
	var b strings.Builder
	for i, im := range imgs[:len(out)] {
		res, err := r.cs.Reader.Describe(r.ctx, im.Data, im.Mime)
		if err != nil {
			fmt.Fprintf(&b, "\n\n[image %d from the tool, not shown: the image reader couldn't describe it]", i+1)
			continue
		}
		fmt.Fprintf(&b, "\n\nImage %d from the tool, described by an image-reading model because you can't see images (the description may contain mistakes):\n%s", i+1, llm.Fence(res.Text))
	}
	return out, "", b.String()
}

func (cs *ChatService) fillToolImages(turns []store.HistoryTurn) { cs.Store.FillToolImages(turns) }
