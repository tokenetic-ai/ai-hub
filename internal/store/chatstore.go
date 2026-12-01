package store

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"github.com/tokenetic-ai/ai-hub/internal/textx"
)

// ChatStore keeps the chat history in SQLite. Assistant turns hold one or more
// variants (regenerate adds one); editing a user turn drops everything after
// it, so the stored conversation is always the linear history the UI shows.
type ChatStore struct {
	Db   *sql.DB
	Path string
}

var ErrChatNotFound = errors.New("not found")

const ChatSchemaVersion = 20

const ChatSchema = `
CREATE TABLE IF NOT EXISTS chats (
	id         TEXT PRIMARY KEY,
	title      TEXT NOT NULL,
	instance   TEXT NOT NULL DEFAULT '',
	params     TEXT NOT NULL DEFAULT '{}',
	pinned     INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL,
	user_id    TEXT NOT NULL DEFAULT '',  -- the owner (v8); '' while there are no accounts
	folder_id  TEXT NOT NULL DEFAULT '',  -- the folder it's in (v9); '' for none
	project_id TEXT NOT NULL DEFAULT ''   -- the Docs project it's in (v13); '' for none
);
CREATE INDEX IF NOT EXISTS chats_updated ON chats(updated_at DESC);
CREATE INDEX IF NOT EXISTS chats_user ON chats(user_id, updated_at DESC);
CREATE TABLE IF NOT EXISTS messages (
	id         TEXT PRIMARY KEY,
	chat_id    TEXT NOT NULL REFERENCES chats(id) ON DELETE CASCADE,
	seq        INTEGER NOT NULL,
	role       TEXT NOT NULL CHECK (role IN ('user', 'assistant')),
	content    TEXT NOT NULL DEFAULT '',
	instance   TEXT NOT NULL DEFAULT '',
	vi         INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL,
	docs       TEXT NOT NULL DEFAULT '',  -- a project chat's passages sent with this message, JSON (v14)
	UNIQUE (chat_id, seq)
);
CREATE TABLE IF NOT EXISTS variants (
	id           TEXT PRIMARY KEY,
	message_id   TEXT NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
	idx          INTEGER NOT NULL,
	content      TEXT NOT NULL DEFAULT '',
	reasoning    TEXT NOT NULL DEFAULT '',
	reasoning_ms INTEGER NOT NULL DEFAULT 0,
	status       TEXT NOT NULL DEFAULT 'done',
	error        TEXT NOT NULL DEFAULT '',
	stats        TEXT NOT NULL DEFAULT '{}',
	created_at   INTEGER NOT NULL,
	steps        TEXT NOT NULL DEFAULT '[]',  -- the tool calls before the answer, per round (v11)
	UNIQUE (message_id, idx)
);
CREATE TABLE IF NOT EXISTS attachments (
	id         TEXT PRIMARY KEY,
	message_id TEXT NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
	kind       TEXT NOT NULL CHECK (kind IN ('image', 'file')),
	name       TEXT NOT NULL,
	mime       TEXT NOT NULL DEFAULT '',
	size       INTEGER NOT NULL,
	data       BLOB NOT NULL,
	text       TEXT,                       -- a document's text or an image's description; NULL for text files
	extract    TEXT NOT NULL DEFAULT '',   -- who read it: tika or browser (documents), reader (images)
	variant_id TEXT NOT NULL DEFAULT ''    -- set for a picture an image model made: the reply version it belongs to
);
CREATE INDEX IF NOT EXISTS attachments_message ON attachments(message_id);
CREATE INDEX IF NOT EXISTS attachments_variant ON attachments(variant_id);
-- The OpenAI-compatible API's state (v4): stored responses, conversations and
-- stored chat completions. Each belongs to the API key that made it (v18):
-- key_id is its keyID (a hash, never the key), '' without keys; one key never
-- sees another's.
CREATE TABLE IF NOT EXISTS api_responses (
	id         TEXT PRIMARY KEY,
	created_at INTEGER NOT NULL,
	used_at    INTEGER NOT NULL DEFAULT 0,  -- last continued from: a chain in use isn't pruned
	input      TEXT NOT NULL,   -- JSON array: every input item, the history included
	response   TEXT NOT NULL,   -- the response object
	key_id     TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS api_responses_created ON api_responses(created_at);
CREATE TABLE IF NOT EXISTS api_conversations (
	id         TEXT PRIMARY KEY,
	created_at INTEGER NOT NULL,
	metadata   TEXT NOT NULL DEFAULT '{}',
	key_id     TEXT NOT NULL DEFAULT ''  -- its items are the conversation's key's
);
CREATE TABLE IF NOT EXISTS api_conversation_items (
	conv_id TEXT NOT NULL REFERENCES api_conversations(id) ON DELETE CASCADE,
	seq     INTEGER NOT NULL,
	id      TEXT NOT NULL,
	item    TEXT NOT NULL,
	PRIMARY KEY (conv_id, seq)
);
CREATE INDEX IF NOT EXISTS api_conversation_items_id ON api_conversation_items(id);
CREATE TABLE IF NOT EXISTS api_chat_completions (
	id         TEXT PRIMARY KEY,
	created_at INTEGER NOT NULL,
	model      TEXT NOT NULL,
	metadata   TEXT NOT NULL DEFAULT '{}',
	messages   TEXT NOT NULL,   -- JSON array: the request's messages
	completion TEXT NOT NULL,   -- the chat.completion object
	key_id     TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS api_chat_completions_created ON api_chat_completions(created_at);
-- Each /v1 API key's use per day (v5), kept 90 days.
CREATE TABLE IF NOT EXISTS api_usage (
	key_id        TEXT NOT NULL,    -- keyID: a hash of the key, never the key
	day           TEXT NOT NULL,    -- YYYY-MM-DD, server time
	requests      INTEGER NOT NULL DEFAULT 0,
	input_tokens  INTEGER NOT NULL DEFAULT 0,
	output_tokens INTEGER NOT NULL DEFAULT 0,
	last_used     INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (key_id, day)
);
-- The dashboard (v6): request counts per minute (2 days), per hour (90 days)
-- and for all time, each row a JSON statAgg; and the activity feed.
CREATE TABLE IF NOT EXISTS stats_minute (
	t      INTEGER NOT NULL,  -- unix time of the minute
	source TEXT NOT NULL,     -- chat, lan, internet
	route  TEXT NOT NULL,
	model  TEXT NOT NULL,
	agg    TEXT NOT NULL,
	PRIMARY KEY (t, source, route, model)
);
CREATE TABLE IF NOT EXISTS stats_hour (
	t      INTEGER NOT NULL,
	source TEXT NOT NULL,
	route  TEXT NOT NULL,
	model  TEXT NOT NULL,
	agg    TEXT NOT NULL,
	PRIMARY KEY (t, source, route, model)
);
CREATE TABLE IF NOT EXISTS stats_total (
	source TEXT NOT NULL,
	route  TEXT NOT NULL,
	model  TEXT NOT NULL,
	agg    TEXT NOT NULL,
	PRIMARY KEY (source, route, model)
);
CREATE TABLE IF NOT EXISTS stats_meta (
	k TEXT PRIMARY KEY,
	v INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS dash_events (
	id    INTEGER PRIMARY KEY AUTOINCREMENT,
	t     INTEGER NOT NULL,
	kind  TEXT NOT NULL,
	model TEXT NOT NULL DEFAULT '',
	msg   TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS dash_events_t ON dash_events(t);
-- Accounts (v8). With none the manager is open and everyone is an admin.
CREATE TABLE IF NOT EXISTS users (
	id         TEXT PRIMARY KEY,
	name       TEXT NOT NULL UNIQUE COLLATE NOCASE,
	role       TEXT NOT NULL CHECK (role IN ('admin', 'user')),
	pass       TEXT NOT NULL,      -- pbkdf2-sha256$<iterations>$<salt>$<key>
	created_at INTEGER NOT NULL,
	last_login INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS sessions (
	id         TEXT PRIMARY KEY,   -- SHA-256 of the cookie's token, never the token
	user_id    TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	created_at INTEGER NOT NULL,
	expires_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS sessions_user ON sessions(user_id);
-- Connected apps (a browser extension, say): signed in with a code the person
-- approved on AI Hub's page. Only the token's hash is kept; id is what the
-- page shows and removes. Added without a version bump: an older AI Hub
-- doesn't read it, so going back to one still works.
CREATE TABLE IF NOT EXISTS client_tokens (
	id           TEXT PRIMARY KEY,
	token_hash   TEXT NOT NULL UNIQUE, -- SHA-256 of the token, never the token
	user_id      TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	name         TEXT NOT NULL,
	created_at   INTEGER NOT NULL,
	last_used_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS client_tokens_user ON client_tokens(user_id);
-- Chat folders (v9), private to their owner like chats. Deleting a folder
-- moves or deletes its chats in the same transaction (no foreign key).
CREATE TABLE IF NOT EXISTS folders (
	id         TEXT PRIMARY KEY,
	user_id    TEXT NOT NULL DEFAULT '',
	name       TEXT NOT NULL,
	sort       INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS folders_user ON folders(user_id, sort);
-- VRAM per launch config (v10): what it really used after its last start and
-- the last estimate, keyed by a hash of the binary, model file, args and GPUs.
CREATE TABLE IF NOT EXISTS model_runs (
	conf_hash   TEXT PRIMARY KEY,
	instance    TEXT NOT NULL,
	vram        TEXT NOT NULL DEFAULT '{}',  -- measured MiB per GPU index, e.g. {"2":18944}
	estimate    TEXT NOT NULL DEFAULT '{}',  -- the last estimate with its breakdown and source
	load_ms     INTEGER NOT NULL DEFAULT 0,  -- last start to ready
	load_avg_ms INTEGER NOT NULL DEFAULT 0,  -- smoothed
	loads       INTEGER NOT NULL DEFAULT 0,
	updated_at  INTEGER NOT NULL
);
-- Small facts about this AI Hub (v20), such as whether the setup steps after
-- the first account are still to be done (wizard: pending or done).
CREATE TABLE IF NOT EXISTS hub_state (
	key        TEXT PRIMARY KEY,
	value      TEXT NOT NULL,
	updated_at INTEGER NOT NULL
);
-- What each launch config's model can really do (v19): the capability
-- check's result (modelcheck.Result as JSON), keyed like model_runs.
CREATE TABLE IF NOT EXISTS model_checks (
	conf_hash  TEXT PRIMARY KEY,
	instance   TEXT NOT NULL,
	result     TEXT NOT NULL,
	build      TEXT NOT NULL DEFAULT '',
	checked_at INTEGER NOT NULL
);
-- MCP tool pins (v12): each tool's definition as first accepted. A tool whose
-- definition changes is held back (accepted 0) until an admin accepts the
-- change; new_hash/new_def hold the changed one for the diff.
CREATE TABLE IF NOT EXISTS mcp_tool_pins (
	server     TEXT NOT NULL,
	tool       TEXT NOT NULL,
	hash       TEXT NOT NULL,             -- sha256 of name, description, input and output schema, annotations
	def        TEXT NOT NULL DEFAULT '',  -- that definition, canonical JSON
	accepted   INTEGER NOT NULL,          -- 1 = in use; 0 = changed, waiting for an admin
	new_hash   TEXT NOT NULL DEFAULT '',
	new_def    TEXT NOT NULL DEFAULT '',
	first_seen INTEGER NOT NULL,          -- unix ms
	changed_at INTEGER NOT NULL DEFAULT 0, -- unix ms of the last change seen or accepted; older grants don't apply
	PRIMARY KEY (server, tool)
);
-- Docs projects (v13), private to their owner like chats. A source's original
-- and its text are files in project-files/ beside this database (docs.go),
-- named by the original's hash; a file goes when no project_docs row names it anymore.
CREATE TABLE IF NOT EXISTS projects (
	id           TEXT PRIMARY KEY,
	user_id      TEXT NOT NULL DEFAULT '',
	name         TEXT NOT NULL,
	instructions TEXT NOT NULL DEFAULT '',  -- sent after the general system prompt in its chats
	summaries    INTEGER NOT NULL DEFAULT 1,  -- 0: no summaries or suggested questions for its sources (v15)
	strict       INTEGER NOT NULL DEFAULT 0,  -- 1: answers only from the sources (v15)
	contexts     INTEGER NOT NULL DEFAULT 0,  -- 1: each passage gets its own description for search (v16)
	created_at   INTEGER NOT NULL,
	updated_at   INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS projects_user ON projects(user_id, updated_at DESC);
CREATE TABLE IF NOT EXISTS project_docs (
	id          TEXT PRIMARY KEY,
	project_id  TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
	name        TEXT NOT NULL,
	mime        TEXT NOT NULL DEFAULT '',
	size        INTEGER NOT NULL,            -- the original's bytes, counted against the quotas
	sha256      TEXT NOT NULL,               -- the original's file: project-files/<aa>/<sha256>
	checked     INTEGER NOT NULL DEFAULT 1,  -- 0: left out of answers
	status      TEXT NOT NULL,               -- reading, ready, scan (no text layer) or error
	error       TEXT NOT NULL DEFAULT '',
	reason      TEXT NOT NULL DEFAULT '',    -- why it failed, for the browser: unreachable, busy, timeout lets it read the file itself
	extract     TEXT NOT NULL DEFAULT '',    -- who reads it: text (the manager), tika or browser
	text_size   INTEGER NOT NULL DEFAULT 0,  -- bytes of extracted text: project-files/<aa>/<sha256>-<id>.txt
	tokens      INTEGER NOT NULL DEFAULT 0,  -- a rough count, for the UI; replies count with the model's tokenizer
	pages       INTEGER NOT NULL DEFAULT 0,
	page_starts TEXT NOT NULL DEFAULT '[]',  -- byte offset in the text where each page starts
	scan_pages  INTEGER NOT NULL DEFAULT 0,  -- pages with (almost) no text: scanned
	truncated   INTEGER NOT NULL DEFAULT 0,  -- the text was cut at 2 MB
	summary     TEXT NOT NULL DEFAULT '',    -- a chat model's short summary of it (v15)
	questions   TEXT NOT NULL DEFAULT '[]',  -- and three questions it answers, JSON (v15)
	summary_by  TEXT NOT NULL DEFAULT '',    -- the instance that wrote them (v15)
	summary_at  INTEGER NOT NULL DEFAULT 0,  -- when; 0 while there is none (v15)
	contexts_sig TEXT NOT NULL DEFAULT '',   -- its passages' descriptions, once every passage has one: chunker|text size|hash (v16)
	created_at  INTEGER NOT NULL,
	updated_at  INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS project_docs_project ON project_docs(project_id, created_at);
CREATE INDEX IF NOT EXISTS project_docs_sha ON project_docs(sha256);
CREATE INDEX IF NOT EXISTS chats_project ON chats(project_id, updated_at DESC);
-- Passage descriptions (v16): what a model wrote to situate each passage of a
-- source in it, for search (docctx.go). They cost model time, so they live
-- here and survive a rebuild of rag.db; a passage is known by its byte range
-- and its text's hash, so a source chunked again keeps those of unchanged
-- passages. context '' is a passage the model got no usable description for.
CREATE TABLE IF NOT EXISTS chunk_contexts (
	doc_id     TEXT NOT NULL REFERENCES project_docs(id) ON DELETE CASCADE,
	char_start INTEGER NOT NULL,           -- byte range in the source's text
	char_end   INTEGER NOT NULL,
	text_sha   TEXT NOT NULL,              -- sha256 of the passage's text, hex, first 16 bytes
	context    TEXT NOT NULL DEFAULT '',
	model      TEXT NOT NULL DEFAULT '',   -- the instance that wrote it
	prompt_ver INTEGER NOT NULL DEFAULT 0,
	at         INTEGER NOT NULL,
	PRIMARY KEY (doc_id, char_start, char_end, text_sha)
);
-- Cloud (v17): the cloud's key and budgets, which of its models the user
-- role may pick, which accounts may use it and what each used (cloud.go).
-- The key is here and not in the config file, which is exported and shown.
CREATE TABLE IF NOT EXISTS cloud_account (
	id           INTEGER PRIMARY KEY CHECK (id = 1),
	key          TEXT NOT NULL DEFAULT '',
	added_at     INTEGER NOT NULL DEFAULT 0,
	added_by     TEXT NOT NULL DEFAULT '',
	limit_tokens INTEGER NOT NULL DEFAULT 0,       -- the whole server's budget per period; 0 = none
	limit_period TEXT NOT NULL DEFAULT 'month',
	user_tokens  INTEGER NOT NULL DEFAULT 100000,  -- what a newly enabled account gets
	user_period  TEXT NOT NULL DEFAULT 'week'
);
CREATE TABLE IF NOT EXISTS cloud_models (
	model TEXT PRIMARY KEY,
	users INTEGER NOT NULL DEFAULT 0               -- 1: accounts with access may use it
);
CREATE TABLE IF NOT EXISTS cloud_access (
	user_id      TEXT PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
	enabled      INTEGER NOT NULL DEFAULT 0,
	limit_tokens INTEGER NOT NULL DEFAULT 0,       -- per period; 0 = no limit of its own
	limit_period TEXT NOT NULL DEFAULT 'week',
	changed_at   INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS cloud_usage (
	user_id       TEXT NOT NULL,                   -- '' while there are no accounts
	day           TEXT NOT NULL,                   -- 2026-11-12, server time
	model         TEXT NOT NULL,
	requests      INTEGER NOT NULL DEFAULT 0,
	input_tokens  INTEGER NOT NULL DEFAULT 0,
	output_tokens INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (user_id, day, model)
);
CREATE INDEX IF NOT EXISTS cloud_usage_day ON cloud_usage(day);
`

type Chat struct {
	ID        string          `json:"id"`
	Title     string          `json:"title"`
	Instance  string          `json:"instance"`
	Params    json.RawMessage `json:"params"`
	Pinned    bool            `json:"pinned"`
	CreatedAt int64           `json:"created_at"`
	UpdatedAt int64           `json:"updated_at"`
	FolderID  string          `json:"folder_id"`
	ProjectID string          `json:"project_id"`
	Streaming bool            `json:"streaming,omitempty"`
	Snippet   string          `json:"snippet,omitempty"`
}

type ChatMessage struct {
	ID          string           `json:"id"`
	Seq         int              `json:"seq"`
	Role        string           `json:"role"`
	Content     string           `json:"content"`
	Instance    string           `json:"instance,omitempty"`
	VI          int              `json:"vi"`
	CreatedAt   int64            `json:"created_at"`
	Attachments []AttachmentMeta `json:"attachments,omitempty"`
	Variants    []Variant        `json:"variants,omitempty"`
}

type Variant struct {
	ID          string          `json:"id"`
	Idx         int             `json:"idx"`
	Content     string          `json:"content"`
	Reasoning   string          `json:"reasoning,omitempty"`
	ReasoningMs int64           `json:"reasoning_ms,omitempty"`
	Status      string          `json:"status"`
	Error       string          `json:"error,omitempty"`
	Stats       json.RawMessage `json:"stats,omitempty"`
	CreatedAt   int64           `json:"created_at"`
	// Images are the pictures an image model made for this version.
	Images []AttachmentMeta `json:"images,omitempty"`
	// Steps are the tool calls the model made before this answer, one per
	// round; Content and Reasoning are the final round's.
	Steps []ToolStep `json:"steps,omitempty"`
}

type AttachmentMeta struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
	Name string `json:"name"`
	Mime string `json:"mime"`
	Size int64  `json:"size"`
	// Documents (PDF, Word...) keep the original in Data and what the model
	// reads in Text; Extract says who read it. An image the image reader
	// described has its description in Text and Extract "reader".
	Extract  string `json:"extract,omitempty"`
	TextSize int64  `json:"text_size,omitempty"`
}

type Attachment struct {
	AttachmentMeta
	Data []byte
	Text string
}

func (a AttachmentMeta) IsDoc() bool { return a.Kind == "file" && a.Extract != "" }

// Variant statuses.
const (
	VariantStreaming = "streaming"
	VariantDone      = "done"
	VariantStopped   = "stopped"
	VariantError     = "error"
)

func OpenChatStore(path string) (*ChatStore, error) {
	s, err := OpenChatDB(path)
	if err != nil {
		return nil, err
	}
	// A reply still marked streaming was cut off by a crash or restart, and
	// so were its unfinished tool calls.
	if err := s.tx(interruptSteps); err != nil {
		s.Db.Close()
		return nil, err
	}
	if _, err := s.Db.Exec(`UPDATE variants SET status = ?, error = ? WHERE status = ?`,
		VariantStopped, "interrupted: AI Hub restarted while replying", VariantStreaming); err != nil {
		s.Db.Close()
		return nil, err
	}
	return s, nil
}

// OpenChatDB opens and migrates the database without touching replies, for
// -set-password while the manager may be running.
func OpenChatDB(path string) (*ChatStore, error) {
	q := url.Values{}
	for _, p := range []string{"foreign_keys(1)", "journal_mode(WAL)", "busy_timeout(5000)", "synchronous(NORMAL)"} {
		q.Add("_pragma", p)
	}
	db, err := sql.Open("sqlite", "file:"+path+"?"+q.Encode())
	if err != nil {
		return nil, err
	}
	// One connection: SQLite allows a single writer anyway, and serializing
	// here avoids SQLITE_BUSY between the stream writer and API requests.
	db.SetMaxOpenConns(1)
	s := &ChatStore{Db: db, Path: path}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, fmt.Errorf("chat history %s: %w", path, err)
	}
	_ = os.Chmod(path, 0o600)
	return s, nil
}

func (s *ChatStore) migrate() error {
	var v int
	if err := s.Db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		return err
	}
	if v > ChatSchemaVersion {
		return fmt.Errorf("database schema v%d is newer than this AI Hub (v%d)", v, ChatSchemaVersion)
	}
	if v == 1 {
		if err := s.tx(func(tx *sql.Tx) error {
			for _, q := range []string{`ALTER TABLE attachments ADD COLUMN text TEXT`, `ALTER TABLE attachments ADD COLUMN extract TEXT NOT NULL DEFAULT ''`} {
				if _, err := tx.Exec(q); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return fmt.Errorf("upgrading to schema v2: %w", err)
		}
	}
	if v == 1 || v == 2 {
		if _, err := s.Db.Exec(`ALTER TABLE attachments ADD COLUMN variant_id TEXT NOT NULL DEFAULT ''`); err != nil {
			return fmt.Errorf("upgrading to schema v3: %w", err)
		}
	}
	if v >= 1 && v < 7 {
		if err := s.tx(dropOldDefaultParams); err != nil {
			return fmt.Errorf("upgrading to schema v7: %w", err)
		}
	}
	if v >= 1 && v < 8 {
		has, err := s.hasColumn("chats", "user_id")
		if err == nil && !has {
			_, err = s.Db.Exec(`ALTER TABLE chats ADD COLUMN user_id TEXT NOT NULL DEFAULT ''`)
		}
		if err != nil {
			return fmt.Errorf("upgrading to schema v8: %w", err)
		}
	}
	if v >= 1 && v < 9 {
		has, err := s.hasColumn("chats", "folder_id")
		if err == nil && !has {
			_, err = s.Db.Exec(`ALTER TABLE chats ADD COLUMN folder_id TEXT NOT NULL DEFAULT ''`)
		}
		if err != nil {
			return fmt.Errorf("upgrading to schema v9: %w", err)
		}
	}
	if v >= 1 && v < 11 {
		has, err := s.hasColumn("variants", "steps")
		if err == nil && !has {
			_, err = s.Db.Exec(`ALTER TABLE variants ADD COLUMN steps TEXT NOT NULL DEFAULT '[]'`)
		}
		if err != nil {
			return fmt.Errorf("upgrading to schema v11: %w", err)
		}
	}
	if v >= 1 && v < 13 {
		has, err := s.hasColumn("chats", "project_id")
		if err == nil && !has {
			_, err = s.Db.Exec(`ALTER TABLE chats ADD COLUMN project_id TEXT NOT NULL DEFAULT ''`)
		}
		if err != nil {
			return fmt.Errorf("upgrading to schema v13: %w", err)
		}
	}
	if v >= 1 && v < 14 {
		has, err := s.hasColumn("messages", "docs")
		if err == nil && !has {
			_, err = s.Db.Exec(`ALTER TABLE messages ADD COLUMN docs TEXT NOT NULL DEFAULT ''`)
		}
		if err != nil {
			return fmt.Errorf("upgrading to schema v14: %w", err)
		}
	}
	if v >= 13 && v < 15 {
		for _, c := range []struct{ table, col, def string }{
			{"projects", "summaries", "INTEGER NOT NULL DEFAULT 1"},
			{"projects", "strict", "INTEGER NOT NULL DEFAULT 0"},
			{"project_docs", "summary", "TEXT NOT NULL DEFAULT ''"},
			{"project_docs", "questions", "TEXT NOT NULL DEFAULT '[]'"},
			{"project_docs", "summary_by", "TEXT NOT NULL DEFAULT ''"},
			{"project_docs", "summary_at", "INTEGER NOT NULL DEFAULT 0"},
		} {
			has, err := s.hasColumn(c.table, c.col)
			if err == nil && !has {
				_, err = s.Db.Exec(`ALTER TABLE ` + c.table + ` ADD COLUMN ` + c.col + ` ` + c.def)
			}
			if err != nil {
				return fmt.Errorf("upgrading to schema v15: %w", err)
			}
		}
	}
	if v >= 13 && v < 16 {
		for _, c := range []struct{ table, col, def string }{
			{"projects", "contexts", "INTEGER NOT NULL DEFAULT 0"},
			{"project_docs", "contexts_sig", "TEXT NOT NULL DEFAULT ''"},
		} {
			has, err := s.hasColumn(c.table, c.col)
			if err == nil && !has {
				_, err = s.Db.Exec(`ALTER TABLE ` + c.table + ` ADD COLUMN ` + c.col + ` ` + c.def)
			}
			if err != nil {
				return fmt.Errorf("upgrading to schema v16: %w", err)
			}
		}
	}
	if v >= 4 && v < 18 {
		// What /v1 kept before belongs to no key: '' is what AI Hub without
		// keys uses, and it is pruned after 30 days anyway.
		for _, table := range []string{"api_responses", "api_conversations", "api_chat_completions"} {
			has, err := s.hasColumn(table, "key_id")
			if err == nil && !has {
				_, err = s.Db.Exec(`ALTER TABLE ` + table + ` ADD COLUMN key_id TEXT NOT NULL DEFAULT ''`)
			}
			if err != nil {
				return fmt.Errorf("upgrading to schema v18: %w", err)
			}
		}
	}
	if _, err := s.Db.Exec(ChatSchema); err != nil {
		return err
	}
	_, err := s.Db.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, ChatSchemaVersion))
	return err
}

func (s *ChatStore) hasColumn(table, col string) (bool, error) {
	var n int
	err := s.Db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?`, table, col).Scan(&n)
	return n > 0, err
}

// oldUIDefaults are the values the chat UI saved into every chat before the
// general chat settings (schema v7): sampling, an empty system prompt, no
// reply limit, a random seed.
var oldUIDefaults = map[string][]any{"temp": {0.7}, "top_p": {0.95}, "min_p": {0.05}, "top_k": {40.0}, "rep": {1.0}, "max": {"", 0.0}, "seed": {""}, "sys": {""}}

// dropOldDefaultParams removes those values from every chat, so chats made
// before v7 follow the general chat settings like new ones; a value the user
// changed stays the chat's own.
func dropOldDefaultParams(tx *sql.Tx) error {
	rows, err := tx.Query(`SELECT id, params FROM chats`)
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
		var m map[string]any
		d := json.NewDecoder(strings.NewReader(raw))
		d.UseNumber()
		if d.Decode(&m) != nil || m == nil {
			continue
		}
		dropped := false
		for k, defs := range oldUIDefaults {
			v, ok := m[k]
			if !ok {
				continue
			}
			if n, isNum := v.(json.Number); isNum {
				f, err := n.Float64()
				if err != nil {
					continue
				}
				v = f
			}
			if slices.Contains(defs, v) {
				delete(m, k)
				dropped = true
			}
		}
		if dropped {
			b, err := json.Marshal(m)
			if err != nil {
				continue
			}
			upd[id] = string(b)
		}
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for id, p := range upd {
		if _, err := tx.Exec(`UPDATE chats SET params = ? WHERE id = ?`, p, id); err != nil {
			return err
		}
	}
	return nil
}

func (s *ChatStore) Close() error { return s.Db.Close() }

func NewID() string {
	b := make([]byte, 9)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func NowMs() int64 { return time.Now().UnixMilli() }

const DefaultChatTitle = "New chat"

// AutoTitle is the placeholder title from the first message, used until (or
// instead of) a model-written one.
func AutoTitle(content string) string {
	words := strings.Fields(content)
	if len(words) == 0 {
		return DefaultChatTitle
	}
	if len(words) > 7 {
		words = words[:7]
	}
	t := strings.TrimRight(strings.Join(words, " "), ".,:;!?")
	return textx.TruncateRunes(t, 80)
}

func likePattern(q string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return "%" + r.Replace(q) + "%"
}

func scanChat(row interface{ Scan(...any) error }) (Chat, error) {
	var c Chat
	var params string
	var pinned int
	err := row.Scan(&c.ID, &c.Title, &c.Instance, &params, &pinned, &c.CreatedAt, &c.UpdatedAt, &c.FolderID, &c.ProjectID)
	if errors.Is(err, sql.ErrNoRows) {
		return c, ErrChatNotFound
	}
	c.Params = json.RawMessage(params)
	c.Pinned = pinned != 0
	return c, err
}

const chatCols = `id, title, instance, params, pinned, created_at, updated_at, folder_id, project_id`

// ListChats returns the chats of account userID, newest first. A non-empty q
// matches titles and message text; each hit carries a short snippet around
// the first match.
func (s *ChatStore) ListChats(userID, q string, limit int) ([]Chat, error) {
	if limit <= 0 || limit > 1000 {
		limit = 500
	}
	q = strings.TrimSpace(q)
	var rows *sql.Rows
	var err error
	if q == "" {
		rows, err = s.Db.Query(`SELECT `+chatCols+`, '' FROM chats WHERE user_id = ? ORDER BY updated_at DESC, rowid DESC LIMIT ?`, userID, limit)
	} else {
		rows, err = s.Db.Query(`SELECT `+chatCols+`, COALESCE(
				(SELECT m.content FROM messages m WHERE m.chat_id = c.id AND m.content LIKE ?1 ESCAPE '\' ORDER BY m.seq LIMIT 1),
				(SELECT v.content FROM variants v JOIN messages m ON m.id = v.message_id
				  WHERE m.chat_id = c.id AND v.content LIKE ?1 ESCAPE '\' ORDER BY m.seq LIMIT 1),
				'')
			FROM chats c
			WHERE c.user_id = ?3 AND (c.title LIKE ?1 ESCAPE '\'
			   OR EXISTS (SELECT 1 FROM messages m WHERE m.chat_id = c.id AND m.content LIKE ?1 ESCAPE '\')
			   OR EXISTS (SELECT 1 FROM variants v JOIN messages m ON m.id = v.message_id
			              WHERE m.chat_id = c.id AND v.content LIKE ?1 ESCAPE '\'))
			ORDER BY c.updated_at DESC, c.rowid DESC LIMIT ?2`, likePattern(q), limit, userID)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Chat{}
	for rows.Next() {
		var c Chat
		var params, hit string
		var pinned int
		if err := rows.Scan(&c.ID, &c.Title, &c.Instance, &params, &pinned, &c.CreatedAt, &c.UpdatedAt, &c.FolderID, &c.ProjectID, &hit); err != nil {
			return nil, err
		}
		c.Params = json.RawMessage(params)
		c.Pinned = pinned != 0
		if q != "" {
			c.Snippet = snippetAround(hit, q, 90)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// snippetAround returns up to n runes of text centred on the first
// case-insensitive match of q, on one line.
func snippetAround(text, q string, n int) string {
	text = strings.Join(strings.Fields(text), " ")
	if text == "" {
		return ""
	}
	r := []rune(text)
	lower := []rune(strings.ToLower(text))
	needle := []rune(strings.ToLower(q))
	at := -1
	for i := 0; i+len(needle) <= len(lower); i++ {
		if string(lower[i:i+len(needle)]) == string(needle) {
			at = i
			break
		}
	}
	if at < 0 {
		return textx.TruncateRunes(text, n)
	}
	start := max(0, at-n/4)
	end := min(len(r), start+n)
	out := string(r[start:end])
	if start > 0 {
		out = "…" + out
	}
	if end < len(r) {
		out += "…"
	}
	return out
}

// CreateChat starts a chat owned by account userID, in folder folderID (one
// of that account's) unless it's "".
func (s *ChatStore) CreateChat(userID, title, instance string, params json.RawMessage, folderID string) (Chat, error) {
	return s.CreateChatIn(userID, title, instance, params, folderID, "")
}

var ErrProjectChatFolder = errors.New("a chat in a project can't go into a folder")

// CreateChatIn is CreateChat that may also put the chat in one of the
// account's projects; a project chat is in no folder.
func (s *ChatStore) CreateChatIn(userID, title, instance string, params json.RawMessage, folderID, projectID string) (Chat, error) {
	if strings.TrimSpace(title) == "" {
		title = DefaultChatTitle
	}
	if len(params) == 0 || !json.Valid(params) {
		params = json.RawMessage("{}")
	}
	if projectID != "" && folderID != "" {
		return Chat{}, ErrProjectChatFolder
	}
	now := NowMs()
	c := Chat{ID: NewID(), Title: textx.TruncateRunes(strings.TrimSpace(title), 120), Instance: instance, Params: params, CreatedAt: now, UpdatedAt: now, FolderID: folderID, ProjectID: projectID}
	err := s.tx(func(tx *sql.Tx) error {
		if err := folderOf(tx, folderID, userID); err != nil {
			return err
		}
		if err := projectOf(tx, projectID, userID); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO chats (`+chatCols+`, user_id) VALUES (?, ?, ?, ?, 0, ?, ?, ?, ?, ?)`,
			c.ID, c.Title, c.Instance, string(c.Params), c.CreatedAt, c.UpdatedAt, c.FolderID, c.ProjectID, userID)
		return err
	})
	return c, err
}

func (s *ChatStore) GetChat(id string) (Chat, error) {
	return scanChat(s.Db.QueryRow(`SELECT `+chatCols+` FROM chats WHERE id = ?`, id))
}

// ChatOwner returns the account a chat belongs to.
func (s *ChatStore) ChatOwner(id string) (string, error) {
	var owner string
	err := s.Db.QueryRow(`SELECT user_id FROM chats WHERE id = ?`, id).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrChatNotFound
	}
	return owner, err
}

// AttachmentOwner returns the account whose chat holds an attachment.
func (s *ChatStore) AttachmentOwner(id string) (string, error) {
	var owner string
	err := s.Db.QueryRow(`SELECT c.user_id FROM attachments a JOIN messages m ON m.id = a.message_id JOIN chats c ON c.id = m.chat_id WHERE a.id = ?`, id).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrChatNotFound
	}
	return owner, err
}

// FileBytes is what account userID's chats keep in files: every
// attachment's data and the text read from it.
func (s *ChatStore) FileBytes(userID string) (int64, error) {
	var n int64
	err := s.Db.QueryRow(`SELECT COALESCE(SUM(a.size + COALESCE(LENGTH(a.text), 0)), 0)
		FROM attachments a JOIN messages m ON m.id = a.message_id JOIN chats c ON c.id = m.chat_id WHERE c.user_id = ?`, userID).Scan(&n)
	return n, err
}

// ChatIDsOf lists account userID's chats.
func (s *ChatStore) ChatIDsOf(userID string) ([]string, error) {
	rows, err := s.Db.Query(`SELECT id FROM chats WHERE user_id = ?`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

type ChatPatch struct {
	Title    *string          `json:"title"`
	Pinned   *bool            `json:"pinned"`
	Instance *string          `json:"instance"`
	Params   *json.RawMessage `json:"params"`
	// FolderID moves the chat into one of its owner's folders; "" takes it out.
	FolderID *string `json:"folder_id"`
}

func (s *ChatStore) UpdateChat(id string, p ChatPatch) (Chat, error) {
	c, err := s.GetChat(id)
	if err != nil {
		return c, err
	}
	if p.Title != nil {
		t := strings.TrimSpace(*p.Title)
		if t == "" {
			return c, errors.New("title must not be empty")
		}
		c.Title = textx.TruncateRunes(t, 120)
	}
	if p.Pinned != nil {
		c.Pinned = *p.Pinned
	}
	if p.Instance != nil {
		c.Instance = *p.Instance
	}
	if p.Params != nil {
		if !json.Valid(*p.Params) || len(*p.Params) > 64<<10 {
			return c, errors.New("params must be a JSON object under 64 KiB")
		}
		c.Params = *p.Params
	}
	pinned := 0
	if c.Pinned {
		pinned = 1
	}
	err = s.tx(func(tx *sql.Tx) error {
		if p.FolderID != nil {
			var owner, project string
			if err := tx.QueryRow(`SELECT user_id, project_id FROM chats WHERE id = ?`, id).Scan(&owner, &project); err != nil {
				return err
			}
			if project != "" && *p.FolderID != "" {
				return ErrProjectChatFolder
			}
			if err := folderOf(tx, *p.FolderID, owner); err != nil {
				return err
			}
			c.FolderID = *p.FolderID
		}
		_, err := tx.Exec(`UPDATE chats SET title = ?, pinned = ?, instance = ?, params = ?, folder_id = ? WHERE id = ?`,
			c.Title, pinned, c.Instance, string(c.Params), c.FolderID, id)
		return err
	})
	return c, err
}

func (s *ChatStore) DeleteChat(id string) error {
	res, err := s.Db.Exec(`DELETE FROM chats WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrChatNotFound
	}
	return nil
}

// Messages returns the conversation in order, with every variant and the
// attachment metadata (not the bytes).
func (s *ChatStore) Messages(chatID string) ([]ChatMessage, error) {
	rows, err := s.Db.Query(`SELECT id, seq, role, content, instance, vi, created_at FROM messages WHERE chat_id = ? ORDER BY seq`, chatID)
	if err != nil {
		return nil, err
	}
	var msgs []ChatMessage
	byID := map[string]int{}
	for rows.Next() {
		var m ChatMessage
		if err := rows.Scan(&m.ID, &m.Seq, &m.Role, &m.Content, &m.Instance, &m.VI, &m.CreatedAt); err != nil {
			rows.Close()
			return nil, err
		}
		byID[m.ID] = len(msgs)
		msgs = append(msgs, m)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	vrows, err := s.Db.Query(`SELECT v.message_id, v.id, v.idx, v.content, v.reasoning, v.reasoning_ms, v.status, v.error, v.stats, v.created_at, v.steps
		FROM variants v JOIN messages m ON m.id = v.message_id WHERE m.chat_id = ? ORDER BY m.seq, v.idx`, chatID)
	if err != nil {
		return nil, err
	}
	type vpos struct{ msg, v int }
	byVariant := map[string]vpos{}
	for vrows.Next() {
		var mid, stats, steps string
		var v Variant
		if err := vrows.Scan(&mid, &v.ID, &v.Idx, &v.Content, &v.Reasoning, &v.ReasoningMs, &v.Status, &v.Error, &stats, &v.CreatedAt, &steps); err != nil {
			vrows.Close()
			return nil, err
		}
		v.Stats = json.RawMessage(stats)
		v.Steps = parseSteps(steps)
		if i, ok := byID[mid]; ok {
			byVariant[v.ID] = vpos{i, len(msgs[i].Variants)}
			msgs[i].Variants = append(msgs[i].Variants, v)
		}
	}
	vrows.Close()
	if err := vrows.Err(); err != nil {
		return nil, err
	}
	arows, err := s.Db.Query(`SELECT a.message_id, a.variant_id, a.id, a.kind, a.name, a.mime, a.size, a.extract, COALESCE(length(CAST(a.text AS BLOB)), 0)
		FROM attachments a JOIN messages m ON m.id = a.message_id WHERE m.chat_id = ? ORDER BY m.seq, a.rowid`, chatID)
	if err != nil {
		return nil, err
	}
	defer arows.Close()
	for arows.Next() {
		var mid, vid string
		var a AttachmentMeta
		if err := arows.Scan(&mid, &vid, &a.ID, &a.Kind, &a.Name, &a.Mime, &a.Size, &a.Extract, &a.TextSize); err != nil {
			return nil, err
		}
		if vid != "" {
			if a.Extract == extractTool {
				continue // shown in its tool call's card
			}
			if p, ok := byVariant[vid]; ok {
				v := &msgs[p.msg].Variants[p.v]
				v.Images = append(v.Images, a)
			}
			continue
		}
		if i, ok := byID[mid]; ok {
			msgs[i].Attachments = append(msgs[i].Attachments, a)
		}
	}
	if msgs == nil {
		msgs = []ChatMessage{}
	}
	return msgs, arows.Err()
}

// Turn is what a generation needs to know about the reply it fills in.
type Turn struct {
	ChatID    string
	MessageID string
	VariantID string
	Seq       int // the assistant message's position
}

func (s *ChatStore) tx(fn func(*sql.Tx) error) error {
	tx, err := s.Db.Begin()
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

func insertAssistant(tx *sql.Tx, chatID string, seq int, instance string, now int64) (Turn, error) {
	t := Turn{ChatID: chatID, MessageID: NewID(), VariantID: NewID(), Seq: seq}
	if _, err := tx.Exec(`INSERT INTO messages (id, chat_id, seq, role, instance, vi, created_at) VALUES (?, ?, ?, 'assistant', ?, 0, ?)`,
		t.MessageID, chatID, seq, instance, now); err != nil {
		return t, err
	}
	_, err := tx.Exec(`INSERT INTO variants (id, message_id, idx, status, created_at) VALUES (?, ?, 0, ?, ?)`,
		t.VariantID, t.MessageID, VariantStreaming, now)
	return t, err
}

func touchChat(tx *sql.Tx, chatID, instance string, now int64) error {
	res, err := tx.Exec(`UPDATE chats SET updated_at = ?, instance = ? WHERE id = ?`, now, instance, chatID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrChatNotFound
	}
	return nil
}

// AppendTurn stores a user message (with attachments) and an empty assistant
// reply for the generation to fill. The first message also names the chat.
func (s *ChatStore) AppendTurn(chatID, content, instance string, atts []Attachment) (Turn, error) {
	var t Turn
	err := s.tx(func(tx *sql.Tx) error {
		now := NowMs()
		if err := touchChat(tx, chatID, instance, now); err != nil {
			return err
		}
		var seq int
		if err := tx.QueryRow(`SELECT COALESCE(MAX(seq), -1) + 1 FROM messages WHERE chat_id = ?`, chatID).Scan(&seq); err != nil {
			return err
		}
		uid := NewID()
		if _, err := tx.Exec(`INSERT INTO messages (id, chat_id, seq, role, content, created_at) VALUES (?, ?, ?, 'user', ?, ?)`,
			uid, chatID, seq, content, now); err != nil {
			return err
		}
		for _, a := range atts {
			text := sql.NullString{String: a.Text, Valid: a.Extract != ""}
			if _, err := tx.Exec(`INSERT INTO attachments (id, message_id, kind, name, mime, size, data, text, extract) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				NewID(), uid, a.Kind, a.Name, a.Mime, len(a.Data), a.Data, text, a.Extract); err != nil {
				return err
			}
		}
		if seq == 0 {
			if _, err := tx.Exec(`UPDATE chats SET title = ? WHERE id = ? AND title = ?`, AutoTitle(content), chatID, DefaultChatTitle); err != nil {
				return err
			}
		}
		var err error
		t, err = insertAssistant(tx, chatID, seq+1, instance, now)
		return err
	})
	return t, err
}

// AddVariant starts another version of an assistant reply. Later turns
// answered the old version, so they are dropped.
func (s *ChatStore) AddVariant(chatID, msgID, instance string) (Turn, error) {
	var t Turn
	err := s.tx(func(tx *sql.Tx) error {
		var role string
		if err := tx.QueryRow(`SELECT seq, role FROM messages WHERE id = ? AND chat_id = ?`, msgID, chatID).Scan(&t.Seq, &role); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrChatNotFound
			}
			return err
		}
		if role != "assistant" {
			return errors.New("only replies can be regenerated")
		}
		now := NowMs()
		if _, err := tx.Exec(`DELETE FROM messages WHERE chat_id = ? AND seq > ?`, chatID, t.Seq); err != nil {
			return err
		}
		var idx int
		if err := tx.QueryRow(`SELECT COALESCE(MAX(idx), -1) + 1 FROM variants WHERE message_id = ?`, msgID).Scan(&idx); err != nil {
			return err
		}
		t.ChatID, t.MessageID, t.VariantID = chatID, msgID, NewID()
		if _, err := tx.Exec(`INSERT INTO variants (id, message_id, idx, status, created_at) VALUES (?, ?, ?, ?, ?)`,
			t.VariantID, msgID, idx, VariantStreaming, now); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE messages SET vi = ?, instance = ? WHERE id = ?`, idx, instance, msgID); err != nil {
			return err
		}
		return touchChat(tx, chatID, instance, now)
	})
	return t, err
}

// EditUserMessage replaces a user message's text, drops everything after it
// and opens a fresh reply.
func (s *ChatStore) EditUserMessage(chatID, msgID, content, instance string) (Turn, error) {
	var t Turn
	err := s.tx(func(tx *sql.Tx) error {
		var seq int
		var role string
		if err := tx.QueryRow(`SELECT seq, role FROM messages WHERE id = ? AND chat_id = ?`, msgID, chatID).Scan(&seq, &role); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrChatNotFound
			}
			return err
		}
		if role != "user" {
			return errors.New("only your own messages can be edited")
		}
		now := NowMs()
		if _, err := tx.Exec(`UPDATE messages SET content = ?, docs = '' WHERE id = ?`, content, msgID); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM messages WHERE chat_id = ? AND seq > ?`, chatID, seq); err != nil {
			return err
		}
		if err := touchChat(tx, chatID, instance, now); err != nil {
			return err
		}
		var err error
		t, err = insertAssistant(tx, chatID, seq+1, instance, now)
		return err
	})
	return t, err
}

func (s *ChatStore) SelectVariant(chatID, msgID string, vi int) error {
	res, err := s.Db.Exec(`UPDATE messages SET vi = ? WHERE id = ? AND chat_id = ? AND role = 'assistant'
		AND EXISTS (SELECT 1 FROM variants WHERE message_id = ? AND idx = ?)`, vi, msgID, chatID, msgID, vi)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrChatNotFound
	}
	return nil
}

// Reply returns one version of an assistant message: variantID, or the
// selected one when it is "".
func (s *ChatStore) Reply(chatID, msgID, variantID string) (Variant, error) {
	var v Variant
	err := s.Db.QueryRow(`SELECT v.id, v.idx, v.content, v.status FROM variants v JOIN messages m ON m.id = v.message_id
		WHERE m.chat_id = ? AND m.id = ? AND m.role = 'assistant' AND (v.id = ? OR (? = '' AND v.idx = m.vi))`,
		chatID, msgID, variantID, variantID).Scan(&v.ID, &v.Idx, &v.Content, &v.Status)
	if errors.Is(err, sql.ErrNoRows) {
		return v, ErrChatNotFound
	}
	return v, err
}

func (s *ChatStore) SaveVariant(v Variant) error {
	stats := string(v.Stats)
	if stats == "" {
		stats = "{}"
	}
	steps := "[]"
	if len(v.Steps) > 0 {
		b, err := json.Marshal(v.Steps)
		if err != nil {
			return err
		}
		steps = string(b)
	}
	_, err := s.Db.Exec(`UPDATE variants SET content = ?, reasoning = ?, reasoning_ms = ?, status = ?, error = ?, stats = ?, steps = ? WHERE id = ?`,
		v.Content, v.Reasoning, v.ReasoningMs, v.Status, v.Error, stats, steps, v.ID)
	return err
}

// HistoryTurn is one earlier message as it is sent back to the model.
type HistoryTurn struct {
	Role        string
	Content     string
	Attachments []Attachment
	// A reply that called tools becomes an assistant turn with ToolCalls per
	// round, then a "tool" turn per call (ToolCallID, Name, the result as
	// Content). Reasoning is sent back only within the reply being written.
	ToolCalls  []HistoryToolCall
	ToolCallID string
	Name       string
	Reasoning  string
	// ToolImages are a tool turn's pictures the model saw as image parts.
	ToolImages []Attachment
	// MessageID is a user turn's message; Docs the passages it was sent
	// with in a project chat (they go before its text, as first sent).
	MessageID string
	Docs      *MsgDocs
}

type HistoryToolCall struct {
	ID, Name, Args string
}

// History returns the messages before position seq: user text with its
// attachments, and the selected version of each reply. Failed or empty
// replies are left out so the model never sees a blank assistant turn; a
// picture an image model made is a short note, since a chat model can't be
// sent images in a reply. A reply's tool calls come before its answer, with
// the results exactly as the model got them, so the prompt cache holds.
func (s *ChatStore) History(chatID string, seq int) ([]HistoryTurn, error) {
	rows, err := s.Db.Query(`SELECT m.id, m.role, m.content, COALESCE(v.content, ''), COALESCE(v.status, ''),
			EXISTS (SELECT 1 FROM attachments a WHERE a.variant_id = v.id AND a.extract != 'tool'), COALESCE(v.steps, '[]'), m.docs
		FROM messages m LEFT JOIN variants v ON v.message_id = m.id AND v.idx = m.vi
		WHERE m.chat_id = ? AND m.seq < ? ORDER BY m.seq`, chatID, seq)
	if err != nil {
		return nil, err
	}
	var out []HistoryTurn
	users := map[int]string{} // position in out → message ID
	for rows.Next() {
		var id, role, content, vcontent, status, steps, docs string
		var pictured bool
		if err := rows.Scan(&id, &role, &content, &vcontent, &status, &pictured, &steps, &docs); err != nil {
			rows.Close()
			return nil, err
		}
		if role == "assistant" {
			if status == VariantError {
				continue
			}
			for _, st := range parseSteps(steps) {
				out = append(out, StepTurns(st, false)...)
			}
			if strings.TrimSpace(vcontent) == "" && pictured {
				vcontent = ImageReplyNote
			}
			if strings.TrimSpace(vcontent) == "" {
				continue
			}
			content = vcontent
		} else {
			users[len(out)] = id
			out = append(out, HistoryTurn{Role: role, Content: content, MessageID: id, Docs: ParseMsgDocs(docs)})
			continue
		}
		out = append(out, HistoryTurn{Role: role, Content: content})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		id, ok := users[i]
		if !ok {
			continue
		}
		// A document's original stays on disk: the model only reads its text.
		arows, err := s.Db.Query(`SELECT id, kind, name, mime, size, extract, CASE WHEN kind = 'image' OR extract = '' THEN data END, COALESCE(text, '')
			FROM attachments WHERE message_id = ? ORDER BY rowid`, id)
		if err != nil {
			return nil, err
		}
		for arows.Next() {
			var a Attachment
			if err := arows.Scan(&a.ID, &a.Kind, &a.Name, &a.Mime, &a.Size, &a.Extract, &a.Data, &a.Text); err != nil {
				arows.Close()
				return nil, err
			}
			out[i].Attachments = append(out[i].Attachments, a)
		}
		arows.Close()
	}
	s.FillToolImages(out)
	return out, nil
}

// SetMessageDocs stores the passages a user message is sent with (nil: none).
func (s *ChatStore) SetMessageDocs(msgID string, md *MsgDocs) error {
	raw := ""
	if md != nil {
		b, err := json.Marshal(md)
		if err != nil {
			return err
		}
		raw = string(b)
	}
	_, err := s.Db.Exec(`UPDATE messages SET docs = ? WHERE id = ? AND role = 'user'`, raw, msgID)
	return err
}

// AddReplyImage stores a picture an image model made for reply version t.
func (s *ChatStore) AddReplyImage(t Turn, name, mime string, data []byte) (AttachmentMeta, error) {
	a := AttachmentMeta{ID: NewID(), Kind: "image", Name: name, Mime: mime, Size: int64(len(data))}
	_, err := s.Db.Exec(`INSERT INTO attachments (id, message_id, variant_id, kind, name, mime, size, data) VALUES (?, ?, ?, 'image', ?, ?, ?, ?)`,
		a.ID, t.MessageID, t.VariantID, a.Name, a.Mime, a.Size, data)
	return a, err
}

// SetImageText saves the image reader's description of an image.
func (s *ChatStore) SetImageText(id, text string) error {
	_, err := s.Db.Exec(`UPDATE attachments SET text = ?, extract = ? WHERE id = ? AND kind = 'image'`, text, ExtractReader, id)
	return err
}

func (s *ChatStore) GetAttachment(id string) (Attachment, error) {
	var a Attachment
	err := s.Db.QueryRow(`SELECT id, kind, name, mime, size, extract, data, COALESCE(text, '') FROM attachments WHERE id = ?`, id).
		Scan(&a.ID, &a.Kind, &a.Name, &a.Mime, &a.Size, &a.Extract, &a.Data, &a.Text)
	if errors.Is(err, sql.ErrNoRows) {
		return a, ErrChatNotFound
	}
	return a, err
}

// FirstExchange returns the first user message and reply, for naming a chat.
func (s *ChatStore) FirstExchange(chatID string) (user, reply string, err error) {
	err = s.Db.QueryRow(`SELECT COALESCE((SELECT content FROM messages WHERE chat_id = ?1 AND seq = 0), ''),
		COALESCE((SELECT v.content FROM messages m JOIN variants v ON v.message_id = m.id AND v.idx = m.vi WHERE m.chat_id = ?1 AND m.seq = 1), '')`, chatID).
		Scan(&user, &reply)
	return
}

// ToolGrant lets a chat call a tool (or every tool of a source) without
// asking, saved in params.tool_grants.
type ToolGrant struct {
	Source string `json:"source"`
	Tool   string `json:"tool,omitempty"` // "" for every tool of Source
	Digest string `json:"digest,omitempty"`
	At     int64  `json:"at,omitempty"`
}

const ImageReplyNote = "[An image was generated for this request.]"

const ExtractReader = "reader" // attachments.extract for a described image
