package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/logring"
	"github.com/tokenetic-ai/ai-hub/internal/mcp/rpc"
	"github.com/tokenetic-ai/ai-hub/internal/procgroup"
)

// mcpInheritedEnv is all a stdio server gets from AI Hub's own
// environment (the MCP SDKs' default list); everything else, secrets
// included, only through the server's env in config.yaml.
var mcpInheritedEnv = []string{"HOME", "LOGNAME", "PATH", "SHELL", "TERM", "USER"}

const mcpWriteTimeout = 10 * time.Second

func mcpChildEnv(own map[string]string) []string {
	env := map[string]string{}
	for _, k := range mcpInheritedEnv {
		if v, ok := os.LookupEnv(k); ok {
			env[k] = v
		}
	}
	for k, v := range own {
		env[k] = v
	}
	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	sort.Strings(out)
	return out
}

type mcpReply struct {
	msg rpc.RpcMsg
	err error
}

// mcpStdioConn runs a server as a child process in its own process group
// and speaks newline-delimited JSON-RPC over its stdin and stdout.
type mcpStdioConn struct {
	cmd    *exec.Cmd
	stdin  *os.File
	onNote func(method string, params json.RawMessage)
	log    func(string)

	wmu sync.Mutex

	mu      sync.Mutex
	pending map[int64]chan mcpReply
	nextID  int64
	waitErr error

	exited  chan struct{} // the process was reaped
	done    chan struct{} // exited and stdout fully read
	closing atomic.Bool
	closeMu sync.Mutex
}

func startMCPStdio(command string, r config.McpResolved, cwd string, logf func(string), onNote func(string, json.RawMessage)) (*mcpStdioConn, error) {
	if fi, err := os.Stat(command); err != nil {
		return nil, fmt.Errorf("command %s: %w", command, err)
	} else if fi.IsDir() || fi.Mode().Perm()&0o111 == 0 {
		return nil, fmt.Errorf("command %s isn't an executable file", command)
	}
	cmd := exec.Command(command, r.Args...)
	cmd.Env = mcpChildEnv(r.Env)
	cmd.Dir = cwd
	procgroup.SetProcAttrs(cmd)
	inR, inW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	outR, outW := io.Pipe()
	errW := &logring.LineWriter{Add: logf}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = inR, outW, errW
	// A grandchild holding stdout or stderr open mustn't keep Wait from
	// returning once the server itself exited.
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Start(); err != nil {
		inR.Close()
		inW.Close()
		return nil, fmt.Errorf("starting %s: %w", command, err)
	}
	inR.Close()
	c := &mcpStdioConn{cmd: cmd, stdin: inW, onNote: onNote, log: logf, pending: map[int64]chan mcpReply{},
		exited: make(chan struct{}), done: make(chan struct{})}
	go func() {
		err := cmd.Wait()
		errW.Flush()
		c.mu.Lock()
		c.waitErr = err
		c.mu.Unlock()
		outW.Close()
		close(c.exited)
	}()
	go c.read(outR)
	return c, nil
}

func (c *mcpStdioConn) read(r io.Reader) {
	br := bufio.NewReaderSize(r, 64<<10)
	for {
		line, tooBig, err := readFrame(br, mcpMaxFrame)
		if tooBig {
			c.log("[ai-hub] dropped a message over 8 MiB")
			c.failPending(errMCPTooBig)
		} else if len(bytes.TrimSpace(line)) > 0 {
			c.dispatch(line)
		}
		if err != nil {
			break
		}
	}
	<-c.exited
	close(c.done)
}

func (c *mcpStdioConn) dispatch(b []byte) {
	b = bytes.TrimSpace(b)
	if b[0] == '[' {
		var batch []json.RawMessage
		if json.Unmarshal(b, &batch) == nil {
			for _, m := range batch {
				c.dispatchOne(m)
			}
			return
		}
	}
	c.dispatchOne(b)
}

func (c *mcpStdioConn) dispatchOne(b []byte) {
	var m rpc.RpcMsg
	if err := json.Unmarshal(b, &m); err != nil {
		c.log("[ai-hub] not JSON-RPC on stdout: " + rpc.McpOneLine(string(b), 200))
		return
	}
	switch {
	case m.IsRequest():
		c.answer(m)
	case m.Method != "":
		if c.onNote != nil {
			c.onNote(m.Method, m.Params)
		}
	default:
		id, ok := m.IdNum()
		if !ok {
			if m.Error != nil {
				c.log("[ai-hub] the server reported: " + m.Error.Error())
			}
			return
		}
		c.mu.Lock()
		ch := c.pending[id]
		delete(c.pending, id)
		c.mu.Unlock()
		if ch != nil {
			ch <- mcpReply{msg: m}
		}
	}
}

// answer replies to a request from a legacy server: ping, and "not
// supported" for the rest (we declare no client capabilities).
func (c *mcpStdioConn) answer(m rpc.RpcMsg) {
	out := rpc.RpcOut{JSONRPC: "2.0", ID: m.ID}
	if m.Method == "ping" {
		out.Result = struct{}{}
	} else {
		out.Error = &rpc.RpcError{Code: rpc.RpcMethodNotFound, Message: "AI Hub doesn't support " + m.Method}
	}
	go func() { _ = c.send(out) }()
}

func (c *mcpStdioConn) failPending(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, ch := range c.pending {
		delete(c.pending, id)
		ch <- mcpReply{err: err}
	}
}

func (c *mcpStdioConn) send(m rpc.RpcOut) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_ = c.stdin.SetWriteDeadline(time.Now().Add(mcpWriteTimeout))
	if _, err := c.stdin.Write(b); err != nil {
		select {
		case <-c.done:
			return c.exitErr()
		default:
		}
		return fmt.Errorf("writing to the server: %w", err)
	}
	return nil
}

func (c *mcpStdioConn) call(ctx context.Context, method string, params any, _ http.Header) (json.RawMessage, error) {
	select {
	case <-c.done:
		return nil, c.exitErr()
	default:
	}
	c.mu.Lock()
	c.nextID++
	id := c.nextID
	ch := make(chan mcpReply, 1)
	c.pending[id] = ch
	c.mu.Unlock()
	forget := func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}
	if err := c.send(rpc.RpcOut{JSONRPC: "2.0", ID: rpcID(id), Method: method, Params: params}); err != nil {
		forget()
		return nil, err
	}
	select {
	case r := <-ch:
		if r.err != nil {
			return nil, r.err
		}
		if r.msg.Error != nil {
			return nil, r.msg.Error
		}
		if r.msg.Result == nil {
			return nil, errors.New("the server's answer has neither result nor error")
		}
		return r.msg.Result, nil
	case <-ctx.Done():
		forget()
		// initialize must not be cancelled, and a legacy server may not
		// know what to do with a cancelled probe.
		if method != "initialize" && method != "server/discover" {
			_ = c.notify("notifications/cancelled", map[string]any{"requestId": id, "reason": "AI Hub stopped waiting (timeout or Stop)"})
		}
		return nil, ctx.Err()
	case <-c.done:
		return nil, c.exitErr()
	}
}

func (c *mcpStdioConn) notify(method string, params any) error {
	return c.send(rpc.RpcOut{JSONRPC: "2.0", Method: method, Params: params})
}

func (c *mcpStdioConn) setProtocol(string, string) {}

func (c *mcpStdioConn) gone() <-chan struct{} { return c.done }

// exitErr says why the process is gone, with its last stderr line.
func (c *mcpStdioConn) exitErr() error {
	c.mu.Lock()
	werr := c.waitErr
	c.mu.Unlock()
	select {
	case <-c.exited:
	default:
		return nil
	}
	if c.closing.Load() {
		return errors.New("the server was stopped")
	}
	msg := "the server exited"
	if werr != nil {
		msg += " (" + werr.Error() + ")"
	}
	return errors.New(msg)
}

// close ends the child as the spec asks: stdin closed, then SIGTERM, then
// SIGKILL, each after mcpStopWait; then anything left in its process group
// (npx's node, a wrapper's children) is killed too.
func (c *mcpStdioConn) close() {
	c.closeMu.Lock()
	defer c.closeMu.Unlock()
	c.closing.Store(true)
	c.wmu.Lock()
	c.stdin.Close()
	c.wmu.Unlock()
	select {
	case <-c.exited:
	case <-time.After(McpStopWait):
		c.log("[ai-hub] still running " + McpStopWait.String() + " after stdin closed: SIGTERM")
		procgroup.TerminateGroup(c.cmd.Process)
		select {
		case <-c.exited:
		case <-time.After(McpStopWait):
			c.log("[ai-hub] still running after SIGTERM: SIGKILL")
			procgroup.KillGroup(c.cmd.Process)
			<-c.exited
		}
	}
	procgroup.KillGroup(c.cmd.Process)
	<-c.done
}
