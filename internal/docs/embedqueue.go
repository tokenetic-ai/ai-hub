package docs

import (
	"database/sql"
	"errors"
	"log"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/docs/rag"
	"github.com/tokenetic-ai/ai-hub/internal/store"
	"github.com/tokenetic-ai/ai-hub/internal/textx"
)

// embedWorker works the embedding queue until the service stops.
func (d *DocService) embedWorker(v *rag.VecIndex) {
	defer d.wg.Done()
	model := v.Emb.ModelID()
	fails := 0
	wait := func(dur time.Duration) bool {
		t := time.NewTimer(dur)
		defer t.Stop()
		select {
		case <-v.Wake:
		case <-t.C:
		case <-d.ctx.Done():
			return false
		}
		return true
	}
	for d.ctx.Err() == nil {
		batch, err := d.Rag.Pending(rag.EmbedBatch)
		if err != nil {
			log.Printf("docs: embedding queue: %v", err)
			if !wait(indexRetry) {
				return
			}
			continue
		}
		if len(batch) == 0 {
			v.SetState("")
			if d.Rag.Meta("reembed") != "" {
				_ = d.Rag.Tx(func(tx *sql.Tx) error {
					_, err := tx.Exec(`DELETE FROM meta WHERE key = 'reembed'`)
					return err
				})
			}
			select {
			case <-v.Wake:
			case <-d.ctx.Done():
				return
			}
			continue
		}
		if err := v.Emb.Ready(); err != nil {
			v.SetState(rag.EmbedWaitText(err))
			if !wait(rag.EmbedReadyPoll) {
				return
			}
			continue
		}
		texts, err := d.embedTexts(batch)
		if errors.Is(err, store.ErrDocNotFound) {
			continue
		}
		if err != nil {
			log.Printf("docs: embedding: %v", err)
			if !wait(indexRetry) {
				return
			}
			continue
		}
		vecs, err := v.Emb.Embed(d.ctx, texts, false)
		var me *DocModelErr
		changed := false
		switch {
		case d.ctx.Err() != nil:
			return
		case err != nil && errors.As(err, &me) && me.Answered():
			// The embedder refused the input itself: one at a time, so one
			// bad chunk doesn't hold up the rest.
			changed, err = d.embedOneByOne(v, batch, texts, model)
		case err == nil:
			changed, err = d.Rag.StoreVectors(batch, vecs, model)
		}
		if err != nil {
			if d.ctx.Err() != nil {
				return
			}
			delay := rag.EmbedBackoff[min(fails, len(rag.EmbedBackoff)-1)]
			fails++
			v.SetState(rag.EmbedWaitText(err))
			if fails == 1 || fails%10 == 0 {
				log.Printf("docs: embedding: %v (trying again in %s)", err, delay)
			}
			if !wait(delay) {
				return
			}
			continue
		}
		fails = 0
		v.SetState("")
		// Renewed vectors are staged: the cached set stays good until a
		// source swaps them in.
		if changed {
			v.DropProjects(batch[0].Project)
		}
	}
}

// embedTexts are the batch's chunks as the embedder reads them, with
// their source's title as the index has it (storeVectors checks it). A
// source that is gone leaves the index (errDocNotFound: the queue moves on).
func (d *DocService) embedTexts(batch []rag.PendingChunk) ([]string, error) {
	seen := map[string]bool{}
	for _, p := range batch {
		if seen[p.DocID] {
			continue
		}
		seen[p.DocID] = true
		_, err := d.Store.GetDoc(p.DocID)
		if errors.Is(err, store.ErrDocNotFound) {
			if ferr := d.Rag.Forget(p.DocID); ferr != nil {
				return nil, ferr
			}
			return nil, err
		}
		if err != nil {
			return nil, err
		}
	}
	texts := make([]string, len(batch))
	for i, p := range batch {
		texts[i] = rag.EmbedInput(rag.ChunkHead(rag.DocTitle(p.Name), p.Chunk.Section), p.Chunk)
	}
	return texts, nil
}

// embedOneByOne embeds a batch the embedder refused one chunk at a time; a
// chunk it refuses again, even cut to half, is skipped (keyword search
// still finds it).
func (d *DocService) embedOneByOne(v *rag.VecIndex, batch []rag.PendingChunk, texts []string, model string) (changed bool, err error) {
	for i, p := range batch {
		text := texts[i]
		for try := 0; ; try++ {
			vecs, err := v.Emb.Embed(d.ctx, []string{text}, false)
			var me *DocModelErr
			did := false
			switch {
			case err == nil:
				did, err = d.Rag.StoreVectors(batch[i:i+1], vecs, model)
			case errors.As(err, &me) && me.Answered() && try == 0:
				text = textx.CutUTF8(text, len(text)/2)
				continue
			case errors.As(err, &me) && me.Answered():
				log.Printf("docs: %s can't embed a passage of %s, which only keyword search finds: %v", config.DocEmbedderName, p.DocID, err)
				did, err = d.Rag.SkipChunks(p)
			}
			changed = changed || did
			if err != nil {
				return changed, err
			}
			break
		}
	}
	return changed, nil
}
