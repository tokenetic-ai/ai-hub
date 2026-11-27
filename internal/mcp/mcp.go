package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/logring"
	"github.com/tokenetic-ai/ai-hub/internal/mcp/rpc"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
)

// An MCP client of our own (no SDK): JSON-RPC over stdio or Streamable HTTP,
// for both protocol eras: the stateless 2026-07-28 revision ("modern") and
// the initialize-based 2025-11-25 and earlier ("legacy").

const (
	mcpLegacyVersion = "2025-11-25"
	McpEraModern     = "modern"
	McpEraLegacy     = "legacy"
	mcpMaxFrame      = 8 << 20 // one JSON-RPC message, or one SSE event
	mcpLogLines      = 200
)

// mcpLegacyVersions are the initialize-era versions an initialize answer may
// pick; the stdio framing and the tool calls are the same in all of them.
var mcpLegacyVersions = []string{"2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05"}

var mcpClientInfo = map[string]string{"name": "ai-hub", "version": "1.0"}

// Timings, vars so tests can shorten them.
var (
	McpProbeTimeout   = 3 * time.Second  // server/discover on stdio before assuming legacy
	McpConnectTimeout = 60 * time.Second // a start: spawn (npx may download first), probe, initialize
	McpStopWait       = 5 * time.Second  // stdin closed → SIGTERM → SIGKILL
	McpRetryFirst     = 2 * time.Second
	McpRetryMax       = time.Minute
	mcpToolsTTL       = 5 * time.Minute
	McpMinToolsTTL    = 2 * time.Second // floor for a server's ttlMs
)

// Server states, as /api/mcp reports them.
const (
	McpStateStopped  = "stopped"
	mcpStateStarting = "starting"
	McpStateReady    = "ready"
	mcpStateError    = "error"
	mcpStateAuth     = "needs_auth"
	mcpStateEnv      = "missing_env"
)

func rpcID(n int64) json.RawMessage { return json.RawMessage(strconv.FormatInt(n, 10)) }

// isModernError recognises the errors only a 2026-07-28 server sends, which
// is how a probe tells the eras apart. Legacy servers answer an unknown
// method with implementation-defined codes in -32000..-32019 or -326xx.
func isModernError(e *rpc.RpcError) bool {
	return e != nil && (e.Code == rpc.McpHeaderMismatch || e.Code == rpc.McpMissingCapability || e.Code == rpc.McpUnsupportedVersion)
}

func supportedVersions(e *rpc.RpcError) []string {
	var d struct {
		Supported []string `json:"supported"`
	}
	_ = json.Unmarshal(e.Data, &d)
	return d.Supported
}

var (
	errMCPClosed        = errors.New("AI Hub is shutting down")
	errMCPTooBig        = fmt.Errorf("the server sent a message over %d MiB", mcpMaxFrame>>20)
	errMCPInputRequired = errors.New("this tool needs interaction (questions, sampling or sign-in) that AI Hub doesn't support")
)

// mcpAuthError is a server asking for credentials: the server shows
// needs_auth. Discovery URLs it names are never fetched.
type mcpAuthError struct{ msg string }

func (e *mcpAuthError) Error() string { return e.msg }

// mcpConn is one transport: a child's stdio or an HTTP endpoint.
type mcpConn interface {
	// call sends a request and waits for its result. hdr adds HTTP headers
	// (Mcp-Name, Mcp-Param-*) in the modern era; stdio ignores it.
	call(ctx context.Context, method string, params any, hdr http.Header) (json.RawMessage, error)
	notify(method string, params any) error
	// setProtocol tells the transport the era and version for its headers.
	setProtocol(era, version string)
	// gone is closed when the connection can't be used any more (the
	// process exited); nil for HTTP, which has no connection to lose.
	gone() <-chan struct{}
	close()
}

// mcpSession is a connection whose era is settled.
type mcpSession struct {
	conn         mcpConn
	era          string
	version      string
	serverName   string
	serverVer    string
	instructions string
	pid          int
}

func modernMeta(version string) map[string]any {
	return map[string]any{
		"io.modelcontextprotocol/protocolVersion":    version,
		"io.modelcontextprotocol/clientCapabilities": map[string]any{},
		"io.modelcontextprotocol/clientInfo":         mcpClientInfo,
	}
}

// request sends a request in the session's era: modern ones carry the
// version and capabilities in _meta, and their results a resultType.
func (s *mcpSession) request(ctx context.Context, method string, params map[string]any, hdr http.Header) (json.RawMessage, error) {
	if params == nil {
		params = map[string]any{}
	}
	if s.era == McpEraModern {
		params["_meta"] = modernMeta(s.version)
	}
	res, err := s.conn.call(ctx, method, params, hdr)
	if err != nil {
		var re *rpc.RpcError
		if errors.As(err, &re) && re.Code == rpc.McpMissingCapability {
			return nil, errMCPInputRequired
		}
		return nil, err
	}
	var rt struct {
		ResultType string `json:"resultType"`
	}
	_ = json.Unmarshal(res, &rt)
	switch rt.ResultType {
	case "", "complete":
		return res, nil
	case "input_required":
		return nil, errMCPInputRequired
	default:
		return nil, fmt.Errorf("the server answered with resultType %q, which AI Hub doesn't know", rt.ResultType)
	}
}

type mcpImplInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// negotiate settles the era: a modern probe first (server/discover), then
// the legacy initialize handshake. known is the era seen before for this
// server ("" = probe); a legacy guess that initialize refuses is re-probed.
func negotiate(ctx context.Context, conn mcpConn, transport, known string) (*mcpSession, error) {
	probed := false
	if known != McpEraLegacy {
		sess, legacy, err := probeModern(ctx, conn, transport)
		if err != nil || !legacy {
			return sess, err
		}
		probed = true
	}
	sess, err := initializeLegacy(ctx, conn)
	if err == nil {
		return sess, nil
	}
	var re *rpc.RpcError
	if !probed && errors.As(err, &re) && ctx.Err() == nil {
		// Cached as legacy, but initialize is refused: maybe the server was
		// upgraded to the modern revision.
		if sess, legacy, perr := probeModern(ctx, conn, transport); perr == nil && !legacy {
			return sess, nil
		}
	}
	return nil, err
}

// probeModern asks server/discover. legacy reports a server that isn't
// modern; err is a failure that isn't about the era.
func probeModern(ctx context.Context, conn mcpConn, transport string) (*mcpSession, bool, error) {
	conn.setProtocol(McpEraModern, rpc.McpModernVersion)
	pctx := ctx
	if transport == config.McpStdio {
		var cancel context.CancelFunc
		pctx, cancel = context.WithTimeout(ctx, McpProbeTimeout)
		defer cancel()
	}
	res, err := conn.call(pctx, "server/discover", map[string]any{"_meta": modernMeta(rpc.McpModernVersion)}, nil)
	if err == nil {
		var d struct {
			SupportedVersions []string        `json:"supportedVersions"`
			Instructions      string          `json:"instructions"`
			Meta              json.RawMessage `json:"_meta"`
		}
		if json.Unmarshal(res, &d) != nil || d.SupportedVersions == nil {
			return nil, true, nil // not a DiscoverResult
		}
		if !slices.Contains(d.SupportedVersions, rpc.McpModernVersion) {
			return pickFrom(d.SupportedVersions)
		}
		sess := &mcpSession{conn: conn, era: McpEraModern, version: rpc.McpModernVersion, instructions: d.Instructions}
		var meta map[string]json.RawMessage
		var info mcpImplInfo
		if json.Unmarshal(d.Meta, &meta) == nil && json.Unmarshal(meta["io.modelcontextprotocol/serverInfo"], &info) == nil {
			sess.serverName, sess.serverVer = info.Name, info.Version
		}
		return sess, false, nil
	}
	var re *rpc.RpcError
	switch {
	case errors.As(err, &re) && isModernError(re):
		switch re.Code {
		case rpc.McpUnsupportedVersion:
			return pickFrom(supportedVersions(re))
		case rpc.McpMissingCapability:
			return nil, false, fmt.Errorf("the server needs client capabilities AI Hub doesn't have: %s", rpc.McpOneLine(string(re.Data), 200))
		default:
			return nil, false, fmt.Errorf("the server refused AI Hub's request headers: %w", re)
		}
	case errors.As(err, &re):
		return nil, true, nil
	case transport == config.McpStdio && pctx.Err() != nil && ctx.Err() == nil:
		return nil, true, nil // no answer in time: legacy servers may ignore pre-initialize requests
	case transport == config.McpHTTP && isLegacyHTTPRefusal(err):
		return nil, true, nil
	}
	return nil, false, err
}

// pickFrom handles a modern server that doesn't speak our modern version:
// fall back to initialize if it lists a legacy one too.
func pickFrom(supported []string) (*mcpSession, bool, error) {
	for _, v := range supported {
		if slices.Contains(mcpLegacyVersions, v) {
			return nil, true, nil
		}
	}
	return nil, false, fmt.Errorf("no protocol version in common: the server speaks %s; AI Hub speaks %s and %s", strings.Join(supported, ", "), rpc.McpModernVersion, mcpLegacyVersion)
}

func initializeLegacy(ctx context.Context, conn mcpConn) (*mcpSession, error) {
	conn.setProtocol(McpEraLegacy, "")
	res, err := conn.call(ctx, "initialize", map[string]any{
		"protocolVersion": mcpLegacyVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      mcpClientInfo,
	}, nil)
	if err != nil {
		return nil, err
	}
	var r struct {
		ProtocolVersion string      `json:"protocolVersion"`
		ServerInfo      mcpImplInfo `json:"serverInfo"`
		Instructions    string      `json:"instructions"`
	}
	if err := json.Unmarshal(res, &r); err != nil {
		return nil, fmt.Errorf("the server's initialize answer isn't valid: %v", err)
	}
	if !slices.Contains(mcpLegacyVersions, r.ProtocolVersion) {
		return nil, fmt.Errorf("the server answered initialize with protocol version %q, which AI Hub doesn't speak", r.ProtocolVersion)
	}
	conn.setProtocol(McpEraLegacy, r.ProtocolVersion)
	if err := conn.notify("notifications/initialized", nil); err != nil {
		return nil, fmt.Errorf("sending notifications/initialized: %w", err)
	}
	return &mcpSession{conn: conn, era: McpEraLegacy, version: r.ProtocolVersion, serverName: r.ServerInfo.Name,
		serverVer: r.ServerInfo.Version, instructions: r.Instructions}, nil
}

// mcpLog is a server's captured stderr, plus AI Hub's notes about it.
type mcpLog struct {
	mu sync.Mutex
	rb *logring.RingBuffer
}

func newMCPLog() *mcpLog { return &mcpLog{rb: logring.NewRingBuffer(mcpLogLines)} }

func (l *mcpLog) add(line string) {
	l.mu.Lock()
	l.rb.Add(line)
	l.mu.Unlock()
}

func (l *mcpLog) Lines() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.rb.Lines()
}

// McpServer supervises one configured server: started on first use (or at
// boot with preload), restarted with backoff when a stdio child exits, its
// era and tool list cached.
type McpServer struct {
	Id     string
	Conf   config.MCPServerConf
	Logs   *mcpLog
	lookup func(string) (string, bool) // the environment ${VAR} comes from
	ctx    context.Context             // cancelled by close
	cancel context.CancelFunc

	mu        sync.Mutex
	state     string
	err       string
	era       string // learned era, kept across restarts until a restart by hand
	sess      *mcpSession
	starting  chan struct{} // closed when the running start ends
	wanted    bool          // started once: keep a stdio child running
	closed    bool
	backoff   time.Duration
	retryAt   time.Time
	retry     *time.Timer
	startedAt time.Time
	restarts  int

	tools    []McpTool
	dropped  []string
	toolsFor *mcpSession // the session the list came from
	toolsAt  time.Time
	toolsTTL time.Duration
	toolsErr string
	listing  *mcpListing
}

func NewMCPServer(id string, conf config.MCPServerConf, lookup func(string) (string, bool)) *McpServer {
	ctx, cancel := context.WithCancel(context.Background())
	return &McpServer{Id: id, Conf: conf, Logs: newMCPLog(), lookup: lookup, ctx: ctx, cancel: cancel,
		state: McpStateStopped, backoff: McpRetryFirst}
}

func (s *McpServer) Note(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	s.Logs.add("[ai-hub] " + msg)
	log.Printf("[mcp %s] %s", s.Id, msg)
}

// session returns a ready session, starting the server if needed and
// waiting for a start in progress. During the backoff after a failure it
// fails at once with that failure.
func (s *McpServer) session(ctx context.Context) (*mcpSession, error) {
	for {
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return nil, errMCPClosed
		}
		if s.sess != nil {
			sess := s.sess
			s.mu.Unlock()
			return sess, nil
		}
		s.wanted = true
		if s.starting == nil {
			if wait := time.Until(s.retryAt); wait > 0 {
				msg := s.err
				s.mu.Unlock()
				return nil, fmt.Errorf("%s (trying again in %s)", msg, wait.Round(time.Second))
			}
			s.beginStartLocked()
		}
		ch := s.starting
		s.mu.Unlock()
		select {
		case <-ch:
			s.mu.Lock()
			failed := s.sess == nil && s.starting == nil && !s.closed
			msg := s.err
			s.mu.Unlock()
			if failed {
				return nil, errors.New(msg)
			}
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (s *McpServer) beginStartLocked() {
	done := make(chan struct{})
	s.starting = done
	s.state, s.err = mcpStateStarting, ""
	go s.start(done, s.era)
}

func (s *McpServer) start(done chan struct{}, era string) {
	ctx, cancel := context.WithTimeout(s.ctx, McpConnectTimeout)
	defer cancel()
	sess, err := s.connect(ctx, era)
	if err != nil && ctx.Err() != nil && s.ctx.Err() == nil {
		err = fmt.Errorf("no answer within %s: %w", McpConnectTimeout, err)
	}
	s.mu.Lock()
	defer func() {
		s.starting = nil
		s.mu.Unlock()
		close(done)
	}()
	if s.closed {
		if sess != nil {
			go sess.conn.close()
		}
		return
	}
	if err != nil {
		s.failLocked(err)
		return
	}
	s.sess, s.state, s.err, s.era = sess, McpStateReady, "", sess.era
	s.startedAt = time.Now()
	s.retryAt = time.Time{}
	what := s.Conf.Command
	if s.Conf.Transport() == config.McpHTTP {
		what = s.Conf.ShownURL()
	}
	name := sess.serverName
	if sess.serverVer != "" {
		name += " " + sess.serverVer
	}
	s.Note("ready: %s speaks MCP %s (%s era)%s", what, sess.version, sess.era, strings.TrimSuffix(" as "+name, " as "))
	if ch := sess.conn.gone(); ch != nil {
		go s.watch(sess, ch)
	}
}

// failLocked records a failed start or a lost connection and schedules the
// next try: a stdio child that was in use is restarted by itself; an HTTP
// server or a config problem waits for the next use.
func (s *McpServer) failLocked(err error) {
	var authInfo *mcpAuthError
	var env config.ErrMCPMissingEnv
	switch {
	case errors.As(err, &env):
		s.state = mcpStateEnv
	case errors.As(err, &authInfo):
		s.state = mcpStateAuth
	default:
		s.state = mcpStateError
	}
	s.err = err.Error()
	s.retryAt = time.Now().Add(s.backoff)
	s.Note("%s; next try in %s", s.err, s.backoff)
	if s.Conf.Transport() == config.McpStdio && s.wanted && s.state == mcpStateError {
		if s.retry != nil {
			s.retry.Stop()
		}
		s.retry = time.AfterFunc(s.backoff, s.retryNow)
	}
	s.backoff = min(s.backoff*2, McpRetryMax)
}

func (s *McpServer) retryNow() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.sess != nil || s.starting != nil || !s.wanted {
		return
	}
	s.retryAt = time.Time{}
	s.beginStartLocked()
}

// watch notices a stdio child exiting by itself.
func (s *McpServer) watch(sess *mcpSession, gone <-chan struct{}) {
	<-gone
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sess != sess || s.closed {
		return
	}
	s.sess = nil
	s.restarts++
	if time.Since(s.startedAt) > time.Minute {
		s.backoff = McpRetryFirst
	}
	err := errors.New("the server stopped")
	if c, ok := sess.conn.(*mcpStdioConn); ok {
		err = c.exitErr()
	}
	s.failLocked(err)
}

// dropSession forgets a session the server no longer knows (an expired
// legacy HTTP session), so the next use starts a new one.
func (s *McpServer) dropSession(sess *mcpSession) {
	s.mu.Lock()
	if s.sess == sess {
		s.sess = nil
		s.state = McpStateStopped
	}
	s.mu.Unlock()
	go sess.conn.close()
}

func (s *McpServer) connect(ctx context.Context, era string) (*mcpSession, error) {
	r, err := s.Conf.Resolve(s.lookup)
	if err != nil {
		return nil, err
	}
	var conn mcpConn
	transport := s.Conf.Transport()
	pid := 0
	if transport == config.McpStdio {
		c, err := startMCPStdio(s.Conf.Command, r, s.Conf.Cwd, s.Logs.add, s.onNote)
		if err != nil {
			return nil, err
		}
		conn, pid = c, c.cmd.Process.Pid
		s.Note("started %s (pid %d)", s.Conf.Command, pid)
	} else {
		conn = newMCPHTTP(r, s.Logs.add, s.onNote)
	}
	sess, err := negotiate(ctx, conn, transport, era)
	if err != nil {
		var se *mcpStatusError
		if hc, ok := conn.(*mcpHTTPConn); ok && errors.As(err, &se) && (se.status == http.StatusNotFound || se.status == http.StatusMethodNotAllowed) && oldSSEEndpoint(ctx, hc) {
			err = errors.New("this is the old HTTP+SSE transport (2024-11-05), which is deprecated and not supported: use the server's Streamable HTTP endpoint (often /mcp instead of /sse), or a newer version of the server")
		}
		conn.close()
		if c, ok := conn.(*mcpStdioConn); ok {
			if xe := c.exitErr(); xe != nil && !errors.Is(err, xe) {
				err = fmt.Errorf("%w; %v", err, xe)
			}
		}
		return nil, err
	}
	sess.pid = pid
	return sess, nil
}

// onNote handles notifications from the server: a changed tool list makes
// the next listTools ask again; log messages go to the server's log.
func (s *McpServer) onNote(method string, params json.RawMessage) {
	switch method {
	case "notifications/tools/list_changed":
		s.mu.Lock()
		s.toolsFor = nil
		s.mu.Unlock()
	case "notifications/message":
		var m struct {
			Level string          `json:"level"`
			Data  json.RawMessage `json:"data"`
		}
		if json.Unmarshal(params, &m) == nil {
			text := string(m.Data)
			var str string
			if json.Unmarshal(m.Data, &str) == nil {
				text = str
			}
			s.Logs.add(fmt.Sprintf("[%s] %s", m.Level, rpc.McpOneLine(text, logring.MaxLogLine)))
		}
	}
}

// Restart stops the server and starts it again now, probing its era anew.
func (s *McpServer) Restart() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	if s.retry != nil {
		s.retry.Stop()
	}
	old := s.sess
	s.sess, s.era, s.toolsFor = nil, "", nil
	s.backoff, s.retryAt, s.wanted = McpRetryFirst, time.Time{}, true
	s.state = McpStateStopped
	s.mu.Unlock()
	if old != nil {
		s.Note("restarting")
		old.conn.close()
	}
	s.mu.Lock()
	if !s.closed && s.sess == nil && s.starting == nil {
		s.beginStartLocked()
	}
	s.mu.Unlock()
}

func (s *McpServer) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	s.cancel()
	if s.retry != nil {
		s.retry.Stop()
	}
	old := s.sess
	s.sess, s.state = nil, McpStateStopped
	starting := s.starting
	s.mu.Unlock()
	if old != nil {
		old.conn.close()
	}
	if starting != nil {
		<-starting
	}
}

// McpManager holds every configured server.
type McpManager struct {
	Servers []*McpServer // by id
	// For the chat (mcpchat.go): the tool pins in chats.db (nil without
	// it), the call counts, the activity feed.
	Pins   *mcpPins
	calls  mcpCallStats
	Events *supervisor.EventLog
}

// NewMCPManager is nil when config.yaml lists no MCP servers.
func NewMCPManager(c config.MCPConf) *McpManager {
	ids := c.Ids()
	if len(ids) == 0 {
		return nil
	}
	all := c.All()
	m := &McpManager{}
	for _, id := range ids {
		m.Servers = append(m.Servers, NewMCPServer(id, all[id], nil))
	}
	return m
}

func (m *McpManager) Server(id string) *McpServer {
	if m == nil {
		return nil
	}
	for _, s := range m.Servers {
		if s.Id == id {
			return s
		}
	}
	return nil
}

// Boot starts the servers marked preload.
func (m *McpManager) Boot() {
	if m == nil {
		return
	}
	for _, s := range m.Servers {
		if s.Conf.Preload {
			s.mu.Lock()
			s.wanted = true
			if s.sess == nil && s.starting == nil && !s.closed {
				s.beginStartLocked()
			}
			s.mu.Unlock()
		}
	}
}

// Close stops every server, the stdio children in parallel.
func (m *McpManager) Close() {
	if m == nil {
		return
	}
	var wg sync.WaitGroup
	for _, s := range m.Servers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.Close()
		}()
	}
	wg.Wait()
}

// readFrame reads one newline-terminated line of at most max bytes. A longer
// line is skipped to its end and reported as tooBig.
func readFrame(br *bufio.Reader, max int) (line []byte, tooBig bool, err error) {
	var buf []byte
	for {
		chunk, err := br.ReadSlice('\n')
		if !tooBig {
			if len(buf)+len(chunk) > max+2 {
				tooBig, buf = true, nil
			} else {
				buf = append(buf, chunk...)
			}
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if tooBig {
			return nil, true, err
		}
		return bytes.TrimRight(buf, "\r\n"), false, err
	}
}
