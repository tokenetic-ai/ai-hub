package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
)

// ToolStep is one round of a reply in which the model called tools: what it
// thought and wrote before the calls, and the calls.
type ToolStep struct {
	Round       int        `json:"round"`
	Reasoning   string     `json:"reasoning,omitempty"` // raw, sent back byte for byte within the reply
	ReasoningMs int64      `json:"reasoning_ms,omitempty"`
	Content     string     `json:"content,omitempty"`
	Calls       []ToolCall `json:"calls"`
}

type ToolCall struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Source string `json:"source,omitempty"`
	// Args is the arguments' JSON exactly as the model wrote it.
	Args string `json:"args"`
	// Doing and Label are the card's line while it runs and after.
	Doing  string `json:"doing,omitempty"`
	Label  string `json:"label,omitempty"`
	Status string `json:"status"`
	// Asking: the call waits for its user's answer now. Desc is the tool's
	// description, kept for the approval card of a tool that asks.
	Asking bool   `json:"asking,omitempty"`
	Desc   string `json:"desc,omitempty"`
	// Result is exactly what the model got back.
	Result  string          `json:"result,omitempty"`
	Summary string          `json:"summary,omitempty"`
	Display json.RawMessage `json:"display,omitempty"`
	Error   string          `json:"error,omitempty"`
	Started int64           `json:"started,omitempty"`
	Ms      int64           `json:"ms,omitempty"`
	// Decided is how it was let run or not: auto, grant, once, chat_tool,
	// chat_source, deny, timeout.
	Decided string `json:"decided,omitempty"`
	Reason  string `json:"reason,omitempty"` // the user's reason for a denial
	// Effect is what an MCP tool says it does (read, write, destructive).
	Effect string `json:"effect,omitempty"`
	// Images are the pictures the tool returned, stored as attachments of
	// the reply; ImagesTo is "model" when the model got them as image parts
	// (else the result text describes or mentions them).
	Images   []ToolCallImage `json:"images,omitempty"`
	ImagesTo string          `json:"images_to,omitempty"`
}

type ToolCallImage struct {
	ID   string `json:"id"`
	Mime string `json:"mime"`
}

const CallPending = "pending"

const CallApproved = "approved"

const CallRunning = "running"

const CallInterrupted = "interrupted"

func UnfinishedCall(status string) bool {
	return status == CallPending || status == CallApproved || status == CallRunning
}

func parseSteps(raw string) []ToolStep {
	var steps []ToolStep
	if raw == "" || raw == "[]" || json.Unmarshal([]byte(raw), &steps) != nil {
		return nil
	}
	return steps
}

// StepTurns is a step as messages: the assistant's calls, then one tool
// message per call with its stored result. reasoning sends the step's
// reasoning back (only within the reply being written).
func StepTurns(st ToolStep, reasoning bool) []HistoryTurn {
	a := HistoryTurn{Role: "assistant", Content: st.Content}
	if reasoning {
		a.Reasoning = st.Reasoning
	}
	var results []HistoryTurn
	for _, c := range st.Calls {
		a.ToolCalls = append(a.ToolCalls, HistoryToolCall{ID: c.ID, Name: c.Name, Args: c.Args})
		res := c.Result
		if res == "" {
			res = "This call has no result."
		}
		tr := HistoryTurn{Role: "tool", ToolCallID: c.ID, Name: c.Name, Content: res}
		if c.ImagesTo == ImagesToModel {
			for _, im := range c.Images {
				tr.ToolImages = append(tr.ToolImages, Attachment{AttachmentMeta: AttachmentMeta{ID: im.ID, Kind: "image", Mime: im.Mime}})
			}
		}
		results = append(results, tr)
	}
	return append([]HistoryTurn{a}, results...)
}

// interruptSteps marks the unfinished tool calls of replies cut off by a
// restart.
func interruptSteps(tx *sql.Tx) error {
	rows, err := tx.Query(`SELECT id, steps FROM variants WHERE status = ? AND steps != '[]'`, VariantStreaming)
	if err != nil {
		return err
	}
	upd := map[string]string{}
	for rows.Next() {
		var id, raw string
		if err := rows.Scan(&id, &raw); err != nil {
			rows.Close()
			return err
		}
		steps := parseSteps(raw)
		changed := false
		for si := range steps {
			for ci := range steps[si].Calls {
				c := &steps[si].Calls[ci]
				if UnfinishedCall(c.Status) {
					c.Status, c.Asking, changed = CallInterrupted, false, true
					c.Error, c.Result = "AI Hub restarted before it finished", "This call didn't finish: AI Hub restarted."
				}
			}
		}
		if changed {
			if b, err := json.Marshal(steps); err == nil {
				upd[id] = string(b)
			}
		}
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for id, s := range upd {
		if _, err := tx.Exec(`UPDATE variants SET steps = ? WHERE id = ?`, s, id); err != nil {
			return err
		}
	}
	return nil
}

// AddToolGrant saves g in the chat's params.tool_grants (replacing one for
// the same tool or source) and returns the new params.
func (s *ChatStore) AddToolGrant(chatID string, g ToolGrant) (json.RawMessage, error) {
	var out json.RawMessage
	err := s.tx(func(tx *sql.Tx) error {
		var raw string
		if err := tx.QueryRow(`SELECT params FROM chats WHERE id = ?`, chatID).Scan(&raw); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrChatNotFound
			}
			return err
		}
		m := map[string]any{}
		d := json.NewDecoder(strings.NewReader(raw))
		d.UseNumber()
		if d.Decode(&m) != nil || m == nil {
			m = map[string]any{}
		}
		old, _ := m["tool_grants"].([]any)
		keep := []any{}
		for _, it := range old {
			if o, ok := it.(map[string]any); ok && o["source"] == g.Source && (o["tool"] == g.Tool || (o["tool"] == nil && g.Tool == "")) {
				continue
			}
			keep = append(keep, it)
		}
		m["tool_grants"] = append(keep, g)
		b, err := json.Marshal(m)
		if err != nil {
			return err
		}
		if len(b) > 64<<10 {
			return errors.New("the chat's settings would be over 64 KiB")
		}
		out = b
		_, err = tx.Exec(`UPDATE chats SET params = ? WHERE id = ?`, string(b), chatID)
		return err
	})
	return out, err
}
