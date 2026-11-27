package chat

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/store"
	"github.com/tokenetic-ai/ai-hub/internal/tika"
)

// describeHistory has the reader describe every image in hist that has no
// description yet (sent before image_recognition was on, or while a model
// that sees images was picked), saves each and fills it in. model is the chat
// instance, for the error message.
func (cs *ChatService) describeHistory(ctx context.Context, g *generation, model string, hist []store.HistoryTurn) error {
	var todo []*store.Attachment
	for i := range hist {
		for j := range hist[i].Attachments {
			if a := &hist[i].Attachments[j]; a.Kind == "image" && a.Text == "" {
				todo = append(todo, a)
			}
		}
	}
	if len(todo) == 0 {
		return nil
	}
	what := todo[0].Name
	if len(todo) > 1 {
		what = fmt.Sprintf("%d images", len(todo))
	}
	g.setStatus(fmt.Sprintf("%s is reading %s", config.ReaderName, what))
	defer g.setStatus("")

	errs := make([]error, len(todo))
	done := make(chan struct{})
	var left atomic.Int32
	left.Store(int32(len(todo)))
	for i, a := range todo {
		go func() {
			defer func() {
				if left.Add(-1) == 0 {
					close(done)
				}
			}()
			res, err := cs.Reader.Describe(ctx, a.Data, a.Mime)
			if err != nil {
				errs[i] = err
				return
			}
			a.Text, a.Extract = res.Text, store.ExtractReader
			if err := cs.Store.SetImageText(a.ID, res.Text); err != nil {
				errs[i] = fmt.Errorf("saving the description: %w", err)
			}
		}()
	}
	<-done
	for i, err := range errs {
		if err == nil {
			continue
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var ee *tika.ExtractError
		if errors.As(err, &ee) {
			err = errors.New(strings.TrimSuffix(ee.Msg, "."))
		}
		return fmt.Errorf("%s can't see images, and the image reader couldn't describe %s: %v", model, todo[i].Name, err)
	}
	return nil
}
