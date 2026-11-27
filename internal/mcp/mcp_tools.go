package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/mcp/rpc"
)

// McpTool is one tool of one server, ready for a model.
type McpTool struct {
	Server string `json:"server"`
	// Name is the server's own name for it; ModelName is what a model sees:
	// <server>_<tool> in [A-Za-z0-9_-], at most 64 characters.
	Name        string          `json:"name"`
	ModelName   string          `json:"model_name"`
	Title       string          `json:"title,omitempty"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema"` // root type object, without $schema and x-mcp-header
	Annotations *mcpAnnotations `json:"annotations,omitempty"`
	// Digest hashes the definition as the server sent it (name, description,
	// input and output schema, annotations), for pinning; Def is that
	// definition as canonical JSON, for the diff when it changes.
	Digest string          `json:"digest"`
	Def    json.RawMessage `json:"-"`

	wrapped bool             // the server's schema wasn't an object: it is under "input"
	params  []mcpParamHeader // x-mcp-header properties (modern HTTP)
}

// mcpAnnotations are the server's hints. They are claims of the server, to
// be trusted only as far as the server is.
type mcpAnnotations struct {
	Title           string `json:"title,omitempty"`
	ReadOnlyHint    *bool  `json:"readOnlyHint,omitempty"`
	DestructiveHint *bool  `json:"destructiveHint,omitempty"`
	IdempotentHint  *bool  `json:"idempotentHint,omitempty"`
	OpenWorldHint   *bool  `json:"openWorldHint,omitempty"`
}

func (a *mcpAnnotations) ReadOnly() bool { return a != nil && a.ReadOnlyHint != nil && *a.ReadOnlyHint }

// Destructive defaults to true, as the spec says.
func (a *mcpAnnotations) Destructive() bool {
	return a == nil || a.DestructiveHint == nil || *a.DestructiveHint
}

type mcpParamHeader struct {
	name string
	path []string
}

// mcpResult is a tool call's outcome, for the chat's tool loop: Text for the
// model, Images (PNG or JPEG, signature checked), or Err (the tool failed or
// couldn't be called; the model gets it as the result).
type mcpResult struct {
	Text   string
	Images []mcpImage
	Err    string
}

type mcpImage struct {
	Mime string
	Data []byte
}

// mcpReservedNames are the built-in chat tools' names.
var mcpReservedNames = map[string]bool{"web_search": true, "fetch_url": true}

const (
	mcpMaxPages = 100
	mcpMaxTools = 2000
)

func mcpModelName(server, tool string) string {
	var b strings.Builder
	for _, r := range server + "_" + tool {
		if r == '_' || r == '-' || (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	s := b.String()
	if len(s) > 64 {
		s = s[:64]
	}
	return s
}

// mcpListing is a tools/list in progress; others wait for it.
type mcpListing struct {
	done chan struct{}
	err  error
}

type mcpRawTool struct {
	Name         string          `json:"name"`
	Title        string          `json:"title"`
	Description  string          `json:"description"`
	InputSchema  json.RawMessage `json:"inputSchema"`
	OutputSchema json.RawMessage `json:"outputSchema"`
	Annotations  json.RawMessage `json:"annotations"`
}

// ListTools is the server's tools in its own order, from a cache kept for
// the server's ttlMs (modern) or 5 minutes, and dropped when a legacy server
// says the list changed or the session changes.
func (s *McpServer) ListTools(ctx context.Context) ([]McpTool, error) {
	for attempt := 0; ; attempt++ {
		s.mu.Lock()
		if s.toolsFor != nil && s.toolsFor == s.sess && time.Since(s.toolsAt) < s.toolsTTL {
			out := slices.Clone(s.tools)
			s.mu.Unlock()
			return out, nil
		}
		if l := s.listing; l != nil {
			s.mu.Unlock()
			select {
			case <-l.done:
				if l.err != nil {
					return nil, l.err
				}
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		l := &mcpListing{done: make(chan struct{})}
		s.listing = l
		s.mu.Unlock()

		toolList, dropped, ttl, sess, err := s.fetchTools(ctx)

		s.mu.Lock()
		s.listing = nil
		l.err = err
		close(l.done)
		if err == nil {
			s.tools, s.dropped, s.toolsFor, s.toolsAt, s.toolsTTL, s.toolsErr = toolList, dropped, sess, time.Now(), ttl, ""
		} else {
			s.toolsErr = err.Error()
		}
		s.mu.Unlock()
		if err != nil {
			if attempt == 0 && sess != nil && errors.Is(err, errMCPSessionExpired) {
				s.dropSession(sess)
				continue
			}
			return nil, err
		}
		return slices.Clone(toolList), nil
	}
}

func (s *McpServer) InvalidateTools() {
	s.mu.Lock()
	s.toolsFor = nil
	s.mu.Unlock()
}

func (s *McpServer) fetchTools(ctx context.Context) ([]McpTool, []string, time.Duration, *mcpSession, error) {
	ctx, cancel := context.WithTimeout(ctx, s.Conf.TimeoutOrDefault())
	defer cancel()
	sess, err := s.session(ctx)
	if err != nil {
		return nil, nil, 0, nil, err
	}
	var raws []mcpRawTool
	ttl := mcpToolsTTL
	cursor := ""
	seen := map[string]bool{}
	for page := 0; page < mcpMaxPages; page++ {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		res, err := sess.request(ctx, "tools/list", params, nil)
		if err != nil {
			return nil, nil, 0, sess, fmt.Errorf("listing tools: %w", err)
		}
		var r struct {
			Tools      []mcpRawTool `json:"tools"`
			NextCursor string       `json:"nextCursor"`
			TTLMs      *float64     `json:"ttlMs"`
		}
		if err := json.Unmarshal(res, &r); err != nil {
			return nil, nil, 0, sess, fmt.Errorf("listing tools: the answer isn't a tool list: %v", err)
		}
		if page == 0 && r.TTLMs != nil {
			ttl = min(max(time.Duration(*r.TTLMs)*time.Millisecond, McpMinToolsTTL), time.Hour)
		}
		raws = append(raws, r.Tools...)
		if r.NextCursor == "" || seen[r.NextCursor] || len(raws) >= mcpMaxTools {
			break
		}
		seen[r.NextCursor] = true
		cursor = r.NextCursor
	}
	toolList, dropped := s.convertTools(raws, sess)
	return toolList, dropped, ttl, sess, nil
}

// convertTools keeps the allowed tools, gives each its model name, cleans
// its schema, and drops (with a reason) tools that can't be offered.
func (s *McpServer) convertTools(raws []mcpRawTool, sess *mcpSession) ([]McpTool, []string) {
	checkHeaders := s.Conf.Transport() == config.McpHTTP && sess.era == McpEraModern
	var toolList []McpTool
	var dropped []string
	drop := func(format string, args ...any) {
		msg := fmt.Sprintf(format, args...)
		dropped = append(dropped, msg)
		s.Note("tool dropped: %s", msg)
	}
	taken := map[string]bool{}
	for _, rt := range raws {
		if rt.Name == "" {
			drop("a tool without a name")
			continue
		}
		if len(s.Conf.Tools) > 0 && !slices.Contains(s.Conf.Tools, rt.Name) {
			continue
		}
		schema, wrapped, params, err := cleanMCPSchema(rt.InputSchema, checkHeaders)
		if err != nil {
			drop("%s: %v", rt.Name, err)
			continue
		}
		mn := mcpModelName(s.Id, rt.Name)
		switch {
		case mcpReservedNames[mn]:
			drop("%s: %s is a built-in tool's name", rt.Name, mn)
			continue
		case taken[mn]:
			drop("%s: %s is already another tool's name", rt.Name, mn)
			continue
		}
		taken[mn] = true
		var ann *mcpAnnotations
		if len(rt.Annotations) > 0 && string(rt.Annotations) != "null" {
			a := &mcpAnnotations{}
			if json.Unmarshal(rt.Annotations, a) == nil {
				ann = a
			}
		}
		def := toolDef(rt)
		toolList = append(toolList, McpTool{Server: s.Id, Name: rt.Name, ModelName: mn, Title: rt.Title, Description: rt.Description,
			InputSchema: schema, Annotations: ann, Digest: defDigest(def), Def: def, wrapped: wrapped, params: params})
	}
	return toolList, dropped
}

// toolDigest hashes a definition in a canonical form (keys sorted), so the
// same definition always gives the same digest.
func toolDigest(rt mcpRawTool) string { return defDigest(toolDef(rt)) }

// toolDef is a definition in that canonical form.
func toolDef(rt mcpRawTool) json.RawMessage {
	canon := func(raw json.RawMessage) any {
		var v any
		if len(raw) == 0 || json.Unmarshal(raw, &v) != nil {
			return string(raw)
		}
		return v
	}
	b, _ := json.Marshal(map[string]any{"name": rt.Name, "description": rt.Description, "inputSchema": canon(rt.InputSchema),
		"outputSchema": canon(rt.OutputSchema), "annotations": canon(rt.Annotations)})
	return b
}

func defDigest(def []byte) string {
	sum := sha256.Sum256(def)
	return hex.EncodeToString(sum[:])
}

// cleanMCPSchema makes a schema a model gets: root type object (a
// schema of another type is wrapped as the property "input"), without
// $schema or x-mcp-header. With checkHeaders, it also collects the
// x-mcp-header properties and refuses a tool whose annotations break the
// spec's rules, as Streamable HTTP clients must.
func cleanMCPSchema(raw json.RawMessage, checkHeaders bool) (json.RawMessage, bool, []mcpParamHeader, error) {
	var root any = map[string]any{}
	if len(raw) > 0 && string(raw) != "null" {
		if err := json.Unmarshal(raw, &root); err != nil {
			return nil, false, nil, fmt.Errorf("its inputSchema isn't JSON")
		}
	}
	if b, ok := root.(bool); ok && b {
		root = map[string]any{}
	}
	obj, isObj := root.(map[string]any)
	if isObj {
		switch t := obj["type"].(type) {
		case nil:
			obj["type"] = "object"
		case string:
			isObj = t == "object"
		case []any:
			isObj = slices.Contains(t, any("object"))
			if isObj {
				obj["type"] = "object"
			}
		default:
			isObj = false
		}
	}
	var params []mcpParamHeader
	if checkHeaders {
		seen := map[string]bool{}
		start := root
		if !isObj {
			start = map[string]any{"x": root} // any annotation in it is invalid
		}
		if err := collectMCPHeaders(start, isObj, nil, &params, seen); err != nil {
			return nil, false, nil, err
		}
		sort.Slice(params, func(i, j int) bool { return params[i].name < params[j].name })
	}
	stripMCPHeaderKeys(root)
	wrapped := false
	if !isObj {
		obj = map[string]any{"type": "object", "properties": map[string]any{"input": root}, "required": []string{"input"}}
		wrapped = true
	}
	delete(obj, "$schema")
	out, err := json.Marshal(obj)
	if err != nil {
		return nil, false, nil, err
	}
	return out, wrapped, params, nil
}

// schemaValueKeys hold instances, not schemas: never looked into.
var schemaValueKeys = map[string]bool{"const": true, "enum": true, "default": true, "examples": true}

// collectMCPHeaders finds x-mcp-header annotations. Valid ones sit on a
// string, integer or boolean property reached from the root only through
// "properties"; any other is an error, which drops the tool.
func collectMCPHeaders(n any, static bool, path []string, out *[]mcpParamHeader, seen map[string]bool) error {
	switch v := n.(type) {
	case []any:
		for _, x := range v {
			if err := collectMCPHeaders(x, false, nil, out, seen); err != nil {
				return err
			}
		}
		return nil
	case map[string]any:
		if h, ok := v["x-mcp-header"]; ok {
			name, _ := h.(string)
			typ, _ := v["type"].(string)
			switch {
			case !static || len(path) == 0:
				return fmt.Errorf("x-mcp-header %v isn't on a property reached only through properties", h)
			case name == "" || !config.HttpTokenRe.MatchString(name):
				return fmt.Errorf("x-mcp-header %q isn't a valid header name", name)
			case seen[strings.ToLower(name)]:
				return fmt.Errorf("x-mcp-header %q is used twice", name)
			case typ != "string" && typ != "integer" && typ != "boolean":
				return fmt.Errorf("x-mcp-header %q is on a %v property (only string, integer and boolean may be)", name, v["type"])
			}
			seen[strings.ToLower(name)] = true
			*out = append(*out, mcpParamHeader{name: name, path: slices.Clone(path)})
		}
		for k, x := range v {
			switch {
			case k == "x-mcp-header" || schemaValueKeys[k]:
			case k == "properties":
				props, _ := x.(map[string]any)
				for pk, px := range props {
					if err := collectMCPHeaders(px, static, append(slices.Clone(path), pk), out, seen); err != nil {
						return err
					}
				}
			default:
				if err := collectMCPHeaders(x, false, nil, out, seen); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func stripMCPHeaderKeys(n any) {
	switch v := n.(type) {
	case []any:
		for _, x := range v {
			stripMCPHeaderKeys(x)
		}
	case map[string]any:
		delete(v, "x-mcp-header")
		for k, x := range v {
			switch {
			case schemaValueKeys[k]:
			case k == "properties":
				if props, ok := x.(map[string]any); ok {
					for _, px := range props {
						stripMCPHeaderKeys(px)
					}
				}
			default:
				stripMCPHeaderKeys(x)
			}
		}
	}
}

// paramValue is the argument at an x-mcp-header property's path, as the
// header's text: strings as they are, integers in decimal, booleans
// true/false. Missing or null: no header.
func paramValue(args map[string]any, path []string) (string, bool) {
	var cur any = args
	for _, k := range path {
		m, ok := cur.(map[string]any)
		if !ok {
			return "", false
		}
		cur = m[k]
	}
	switch v := cur.(type) {
	case string:
		return v, true
	case bool:
		return strconv.FormatBool(v), true
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return strconv.FormatInt(n, 10), true
		}
		if f, err := v.Float64(); err == nil && f == float64(int64(f)) {
			return strconv.FormatInt(int64(f), 10), true
		}
		return v.String(), true
	}
	return "", false
}

// mcpArgs parses a model's arguments: a JSON object (nothing counts as {}).
func mcpArgs(raw json.RawMessage) (map[string]any, error) {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return map[string]any{}, nil
	}
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil || m == nil {
		return nil, errors.New("the arguments must be a JSON object")
	}
	return m, nil
}

// CallTool calls one of the server's tools (by its own name) with the
// model's arguments, within the server's timeout. Every failure comes back
// as Err, for the model to read.
func (s *McpServer) CallTool(ctx context.Context, name string, args json.RawMessage) mcpResult {
	if len(s.Conf.Tools) > 0 && !slices.Contains(s.Conf.Tools, name) {
		return mcpResult{Err: fmt.Sprintf("%s isn't one of the tools allowed on %s (Settings, MCP servers)", name, s.Id)}
	}
	argv, err := mcpArgs(args)
	if err != nil {
		return mcpResult{Err: err.Error()}
	}
	timeout := s.Conf.TimeoutOrDefault()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for attempt := 0; ; attempt++ {
		toolList, err := s.ListTools(ctx)
		if err != nil {
			return s.failure(ctx, timeout, err)
		}
		i := slices.IndexFunc(toolList, func(t McpTool) bool { return t.Name == name })
		if i < 0 {
			return mcpResult{Err: fmt.Sprintf("%s has no tool %s (any more)", s.Id, name)}
		}
		tool := toolList[i]
		sess, err := s.session(ctx)
		if err != nil {
			return s.failure(ctx, timeout, err)
		}
		var arguments any = argv
		if tool.wrapped {
			arguments = argv["input"]
		}
		hdr := http.Header{}
		hdr.Set("Mcp-Name", encodeHeaderValue(name))
		for _, p := range tool.params {
			if v, ok := paramValue(argv, p.path); ok {
				hdr.Set("Mcp-Param-"+p.name, encodeHeaderValue(v))
			}
		}
		res, err := sess.request(ctx, "tools/call", map[string]any{"name": name, "arguments": arguments}, hdr)
		if err != nil {
			var re *rpc.RpcError
			switch {
			case attempt == 0 && errors.Is(err, errMCPSessionExpired):
				s.dropSession(sess)
				continue
			case attempt == 0 && errors.As(err, &re) && re.Code == rpc.McpHeaderMismatch:
				// The tool's schema may have changed: list again, then retry.
				s.InvalidateTools()
				continue
			}
			return s.failure(ctx, timeout, err)
		}
		return convertMCPResult(res)
	}
}

func (s *McpServer) failure(ctx context.Context, timeout time.Duration, err error) mcpResult {
	var re *rpc.RpcError
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return mcpResult{Err: fmt.Sprintf("the tool didn't answer within %s", timeout)}
	case errors.Is(ctx.Err(), context.Canceled):
		return mcpResult{Err: "the tool call was stopped"}
	case errors.Is(err, errMCPInputRequired):
		return mcpResult{Err: err.Error()}
	case errors.As(err, &re):
		return mcpResult{Err: "the server refused the call: " + re.Error()}
	}
	return mcpResult{Err: fmt.Sprintf("MCP server %s isn't available: %v", s.Id, err)}
}

// convertMCPResult turns a tools/call result into text and pictures.
func convertMCPResult(raw json.RawMessage) mcpResult {
	var r struct {
		Content           []json.RawMessage `json:"content"`
		StructuredContent json.RawMessage   `json:"structuredContent"`
		IsError           bool              `json:"isError"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return mcpResult{Err: "the server's answer isn't a tool result"}
	}
	var texts []string
	var images []mcpImage
	for _, c := range r.Content {
		var b struct {
			Type     string          `json:"type"`
			Text     string          `json:"text"`
			Data     string          `json:"data"`
			MimeType string          `json:"mimeType"`
			URI      string          `json:"uri"`
			Name     string          `json:"name"`
			Title    string          `json:"title"`
			Resource json.RawMessage `json:"resource"`
		}
		if json.Unmarshal(c, &b) != nil {
			continue
		}
		switch b.Type {
		case "text":
			texts = append(texts, b.Text)
		case "image":
			data, err := decodeB64(b.Data)
			if mime := http.DetectContentType(data); err == nil && (mime == "image/png" || mime == "image/jpeg") {
				images = append(images, mcpImage{Mime: mime, Data: data})
			} else {
				texts = append(texts, fmt.Sprintf("[an image (%s) was left out: not a PNG or JPEG]", orUnknown(b.MimeType)))
			}
		case "audio":
			data, _ := decodeB64(b.Data)
			texts = append(texts, fmt.Sprintf("[audio (%s, %d bytes) was left out: tool audio isn't passed on]", orUnknown(b.MimeType), len(data)))
		case "resource_link":
			name := b.Name
			if name == "" {
				name = b.Title
			}
			texts = append(texts, strings.TrimSpace(fmt.Sprintf("link: %s <%s>", name, b.URI)))
		case "resource":
			var res struct {
				URI      string  `json:"uri"`
				MimeType string  `json:"mimeType"`
				Text     *string `json:"text"`
				Blob     *string `json:"blob"`
			}
			_ = json.Unmarshal(b.Resource, &res)
			switch {
			case res.Text != nil:
				texts = append(texts, *res.Text)
			case res.Blob != nil:
				data, _ := decodeB64(*res.Blob)
				texts = append(texts, fmt.Sprintf("[binary resource %s, %d bytes]", orUnknown(res.MimeType), len(data)))
			}
		default:
			texts = append(texts, fmt.Sprintf("[%s content was left out]", rpc.McpOneLine(b.Type, 40)))
		}
	}
	text := strings.Join(texts, "\n")
	if strings.TrimSpace(text) == "" && len(r.StructuredContent) > 0 && string(r.StructuredContent) != "null" {
		var v any
		if json.Unmarshal(r.StructuredContent, &v) == nil {
			b, _ := json.Marshal(v)
			text = string(b)
		}
	}
	if r.IsError {
		if strings.TrimSpace(text) == "" {
			text = "the tool failed without saying why"
		}
		return mcpResult{Err: text, Images: images}
	}
	return mcpResult{Text: text, Images: images}
}

func decodeB64(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	if b, err := base64.StdEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	return base64.RawStdEncoding.DecodeString(strings.TrimRight(s, "="))
}

func orUnknown(s string) string {
	if s == "" {
		return "unknown type"
	}
	return rpc.McpOneLine(s, 60)
}

// Tools lists the tools of the given servers (every server when none are
// named), in server order then each server's order. A model name two
// servers share goes to the first. Servers that fail are in errs.
func (m *McpManager) Tools(ctx context.Context, ids ...string) ([]McpTool, map[string]error) {
	if m == nil {
		return nil, nil
	}
	var picked []*McpServer
	for _, s := range m.Servers {
		if len(ids) == 0 || slices.Contains(ids, s.Id) {
			picked = append(picked, s)
		}
	}
	lists := make([][]McpTool, len(picked))
	fails := make([]error, len(picked))
	var wg sync.WaitGroup
	for i, s := range picked {
		wg.Add(1)
		go func() {
			defer wg.Done()
			lists[i], fails[i] = s.ListTools(ctx)
		}()
	}
	wg.Wait()
	var out []McpTool
	errs := map[string]error{}
	taken := map[string]string{}
	for i, s := range picked {
		if fails[i] != nil {
			errs[s.Id] = fails[i]
			continue
		}
		for _, t := range lists[i] {
			if other, ok := taken[t.ModelName]; ok {
				s.Note("tool %s left out: its name %s is already %s's", t.Name, t.ModelName, other)
				continue
			}
			taken[t.ModelName] = s.Id
			out = append(out, t)
		}
	}
	return out, errs
}

// CallTool calls a tool by the name the model used.
func (m *McpManager) CallTool(ctx context.Context, modelName string, args json.RawMessage) mcpResult {
	toolList, _ := m.Tools(ctx)
	for _, t := range toolList {
		if t.ModelName == modelName {
			return m.Server(t.Server).CallTool(ctx, t.Name, args)
		}
	}
	return mcpResult{Err: fmt.Sprintf("there is no MCP tool %s", modelName)}
}
