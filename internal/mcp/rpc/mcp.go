package rpc

import (
	"encoding/json"
	"fmt"
	"strings"
)

const McpModernVersion = "2026-07-28"

// JSON-RPC error codes the client looks at.
const (
	RpcMethodNotFound     = -32601
	RpcInvalidParams      = -32602
	McpHeaderMismatch     = -32020
	McpMissingCapability  = -32021
	McpUnsupportedVersion = -32022
)

type RpcMsg struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RpcError       `json:"error,omitempty"`
}

type RpcOut struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  any             `json:"params,omitempty"`
	Result  any             `json:"result,omitempty"`
	Error   *RpcError       `json:"error,omitempty"`
}

type RpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *RpcError) Error() string {
	return fmt.Sprintf("%s (JSON-RPC %d)", McpOneLine(e.Message, 300), e.Code)
}

func (m *RpcMsg) IsRequest() bool { return m.Method != "" && len(m.ID) > 0 && string(m.ID) != "null" }

// IdNum is a response's id as one of ours; ok is false for anything else.
func (m *RpcMsg) IdNum() (int64, bool) {
	var n int64
	if err := json.Unmarshal(m.ID, &n); err != nil {
		return 0, false
	}
	return n, true
}

// oneLine squeezes text onto one line of at most n bytes, for errors.
func McpOneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > n {
		s = strings.ToValidUTF8(s[:n], "") + "…"
	}
	return s
}
