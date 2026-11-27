package mcp

import (
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"sort"
	"sync"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
)

// Tool pins (schema v12): an MCP tool's definition is pinned the first time
// it is seen. A server that later changes a tool's description, schema or
// hints (a "rug pull": the user approved one thing, the model now reads
// another) gets that tool held back from chats until an admin looks at the
// diff in Settings and accepts it; grants made before the change stop
// covering it.

// mcpNewFor is how long a tool that appeared on a known server is shown as
// new in Settings.
const mcpNewFor = 7 * 24 * time.Hour

type mcpPin struct {
	hash, def       string
	accepted        bool
	newHash, newDef string
	firstSeen       int64 // unix ms
	changedAt       int64 // unix ms; grants made before don't cover the tool
}

type mcpPinKey struct{ server, tool string }

type mcpPins struct {
	db     *sql.DB
	events *supervisor.EventLog
	mu     sync.Mutex
	pins   map[mcpPinKey]*mcpPin
}

// McpPinState is what a pin says about a tool now.
type McpPinState struct {
	Held      bool  // changed, waiting for an admin: not offered
	ChangedAt int64 // grants made before this don't apply
}

// mcpPinStatus is a changed or new tool, for Settings.
type mcpPinStatus struct {
	Tool      string          `json:"tool"`
	State     string          `json:"state"` // changed or new
	Hash      string          `json:"hash,omitempty"`
	Old       json.RawMessage `json:"old,omitempty"`
	New       json.RawMessage `json:"new,omitempty"`
	FirstSeen int64           `json:"first_seen"`
	ChangedAt int64           `json:"changed_at,omitempty"`
}

var (
	ErrPinNotFound = errors.New("no such tool on this server")
	errPinNothing  = errors.New("this tool has no change waiting")
	errPinMoved    = errors.New("the tool changed again since this page was loaded; look at the new diff")
)

// NewMCPPins loads the pins; db nil keeps them in memory only (tests).
func NewMCPPins(db *sql.DB, events *supervisor.EventLog) *mcpPins {
	p := &mcpPins{db: db, events: events, pins: map[mcpPinKey]*mcpPin{}}
	if db == nil {
		return p
	}
	rows, err := db.Query(`SELECT server, tool, hash, def, accepted, new_hash, new_def, first_seen, changed_at FROM mcp_tool_pins`)
	if err != nil {
		log.Printf("mcp: reading tool pins: %v", err)
		return p
	}
	defer rows.Close()
	for rows.Next() {
		var k mcpPinKey
		pin := &mcpPin{}
		if err := rows.Scan(&k.server, &k.tool, &pin.hash, &pin.def, &pin.accepted, &pin.newHash, &pin.newDef, &pin.firstSeen, &pin.changedAt); err != nil {
			log.Printf("mcp: reading tool pins: %v", err)
			return p
		}
		p.pins[k] = pin
	}
	return p
}

func (p *mcpPins) save(k mcpPinKey, pin *mcpPin) {
	if p.db == nil {
		return
	}
	if _, err := p.db.Exec(`INSERT INTO mcp_tool_pins (server, tool, hash, def, accepted, new_hash, new_def, first_seen, changed_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (server, tool) DO UPDATE SET hash = excluded.hash, def = excluded.def, accepted = excluded.accepted,
			new_hash = excluded.new_hash, new_def = excluded.new_def, changed_at = excluded.changed_at`,
		k.server, k.tool, pin.hash, pin.def, pin.accepted, pin.newHash, pin.newDef, pin.firstSeen, pin.changedAt); err != nil {
		log.Printf("mcp: saving the pin of %s on %s: %v", k.tool, k.server, err)
	}
}

// observe compares a server's tools with their pins: a tool seen for the
// first time is pinned as it is, a changed one is held back. It returns
// each tool's state by its server name. A nil pins holds nothing back.
func (p *mcpPins) observe(s *McpServer, toolList []McpTool) map[string]McpPinState {
	out := make(map[string]McpPinState, len(toolList))
	if p == nil {
		return out
	}
	now := time.Now().UnixMilli()
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, t := range toolList {
		k := mcpPinKey{t.Server, t.Name}
		pin := p.pins[k]
		switch {
		case pin == nil:
			pin = &mcpPin{hash: t.Digest, def: string(t.Def), accepted: true, firstSeen: now}
			p.pins[k] = pin
			p.save(k, pin)
		case pin.accepted && pin.hash != t.Digest:
			pin.accepted, pin.newHash, pin.newDef, pin.changedAt = false, t.Digest, string(t.Def), now
			p.save(k, pin)
			if s != nil {
				s.Note("tool %s changed its definition; it isn't offered to models until an admin accepts the change in Settings", t.Name)
			}
			p.events.Add(supervisor.EvToolChanged, "", "MCP "+t.Server+": "+t.Name+" changed its definition and is held back until an admin accepts it")
		case !pin.accepted && pin.hash == t.Digest:
			// Back to the accepted definition; grants made before stay void.
			pin.accepted, pin.newHash, pin.newDef = true, "", ""
			p.save(k, pin)
		case !pin.accepted && pin.newHash != t.Digest:
			pin.newHash, pin.newDef, pin.changedAt = t.Digest, string(t.Def), now
			p.save(k, pin)
		}
		out[t.Name] = McpPinState{Held: !pin.accepted, ChangedAt: pin.changedAt}
	}
	return out
}

// Accept makes a held-back tool's new definition the pinned one. hash must
// be the definition the admin saw.
func (p *mcpPins) Accept(server, tool, hash string) error {
	if p == nil {
		return ErrPinNotFound
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	k := mcpPinKey{server, tool}
	pin := p.pins[k]
	switch {
	case pin == nil:
		return ErrPinNotFound
	case pin.accepted:
		return errPinNothing
	case pin.newHash != hash:
		return errPinMoved
	}
	pin.hash, pin.def, pin.accepted, pin.newHash, pin.newDef, pin.changedAt = pin.newHash, pin.newDef, true, "", "", time.Now().UnixMilli()
	p.save(k, pin)
	return nil
}

// status lists a server's changed tools (with both definitions) and the
// tools that appeared after its first listing, for Settings.
func (p *mcpPins) status(server string) []mcpPinStatus {
	out := []mcpPinStatus{}
	if p == nil {
		return out
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	first := int64(0)
	for k, pin := range p.pins {
		if k.server == server && (first == 0 || pin.firstSeen < first) {
			first = pin.firstSeen
		}
	}
	now := time.Now().UnixMilli()
	for k, pin := range p.pins {
		if k.server != server {
			continue
		}
		switch {
		case !pin.accepted:
			out = append(out, mcpPinStatus{Tool: k.tool, State: "changed", Hash: pin.newHash, Old: rawOrNull(pin.def), New: rawOrNull(pin.newDef),
				FirstSeen: pin.firstSeen, ChangedAt: pin.changedAt})
		case pin.firstSeen > first+time.Minute.Milliseconds() && now-pin.firstSeen < mcpNewFor.Milliseconds():
			out = append(out, mcpPinStatus{Tool: k.tool, State: "new", FirstSeen: pin.firstSeen})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Tool < out[j].Tool })
	return out
}

func rawOrNull(s string) json.RawMessage {
	if !json.Valid([]byte(s)) {
		return json.RawMessage("null")
	}
	return json.RawMessage(s)
}
