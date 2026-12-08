// Package protocol holds what the hub's clients and the daemon share: JSON-RPC
// 2.0 helpers, the newline-delimited framing on the hub socket, and the types
// of the control channel's reports.
//
// A connection to the hub socket starts with one hello line naming its
// channel:
//
//	{"jsonrpc":"2.0","method":"mcp-hub/hello","params":{"channel":"mcp","protocol":1,"context":{...}}}
//
// "mcp" carries one agent session's MCP traffic (the shim relays stdio
// over it). "control" carries the control methods (status, servers,
// config edits, subscribe). Every later line is one JSON-RPC message.
package protocol

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"sync"
)

// Version of the hub socket protocol.
const Version = 1

const (
	HelloMethod    = "mcp-hub/hello"
	ChannelMCP     = "mcp"
	ChannelControl = "control"
)

// JSON-RPC error codes.
const (
	ParseError     = -32700
	InvalidRequest = -32600
	MethodNotFound = -32601
	InvalidParams  = -32602
	InternalError  = -32603
)

// Msg is a decoded JSON-RPC message, kept generic so ids and params pass
// through untouched.
type Msg = map[string]any

// Result builds a response.
func Result(id any, result any) Msg {
	return Msg{"jsonrpc": "2.0", "id": id, "result": result}
}

// Error builds an error response.
func Error(id any, code int, message string) Msg {
	return Msg{"jsonrpc": "2.0", "id": id, "error": Msg{"code": code, "message": message}}
}

// Request builds a request.
func Request(id any, method string, params any) Msg {
	return Msg{"jsonrpc": "2.0", "id": id, "method": method, "params": params}
}

// Notification builds a notification.
func Notification(method string, params any) Msg {
	return Msg{"jsonrpc": "2.0", "method": method, "params": params}
}

// ToolError is a tool result that reports a failure to the model (rather
// than a protocol error), so it reads the message and can retry.
func ToolError(id any, message string) Msg {
	return Result(id, Msg{
		"content": []any{Msg{"type": "text", "text": message}},
		"isError": true,
	})
}

// Kind of a message.
type Kind int

const (
	Invalid Kind = iota
	KindRequest
	KindNotification
	KindResponse
)

// Classify says what a message is, with its method and id.
func Classify(m Msg) (Kind, string, any) {
	method, hasMethod := m["method"].(string)
	id, hasID := m["id"]
	if hasID && id == nil {
		hasID = false
	}
	switch {
	case hasMethod && hasID:
		return KindRequest, method, id
	case hasMethod:
		return KindNotification, method, nil
	case hasID:
		if _, ok := m["result"]; ok {
			return KindResponse, "", id
		}
		if _, ok := m["error"]; ok {
			return KindResponse, "", id
		}
	}
	return Invalid, "", nil
}

// Params returns a message's params as an object (nil when absent or not one).
func Params(m Msg) map[string]any {
	p, _ := m["params"].(map[string]any)
	return p
}

// IDKey is a stable string form of a JSON-RPC id, for maps.
func IDKey(id any) string {
	b, _ := json.Marshal(id)
	return string(b)
}

// Encode is a message as one line of JSON (no trailing newline).
func Encode(m any) []byte {
	b, err := json.Marshal(m)
	if err != nil {
		b, _ = json.Marshal(Error(nil, InternalError, err.Error()))
	}
	return b
}

// Decode parses one line. Numbers stay float64 except that whole numbers
// that fit are kept as json.Number, so ids round-trip exactly.
func Decode(line []byte) (any, error) {
	var v any
	dec := json.NewDecoder(bytesReader(line))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	return v, nil
}

// Conn is one hub socket connection: newline-delimited JSON both ways.
// Writes are safe from many goroutines; reads belong to one.
type Conn struct {
	c  net.Conn
	r  *bufio.Reader
	mu sync.Mutex
}

// NewConn wraps a connection.
func NewConn(c net.Conn) *Conn {
	return &Conn{c: c, r: bufio.NewReaderSize(c, 64*1024)}
}

// Dial connects to the hub socket and says which channel this is.
func Dial(socket, channel string, context map[string]any) (*Conn, error) {
	c, err := net.Dial("unix", socket)
	if err != nil {
		return nil, err
	}
	conn := NewConn(c)
	params := map[string]any{"channel": channel, "protocol": Version}
	if context != nil {
		params["context"] = context
	}
	if err := conn.Write(Notification(HelloMethod, params)); err != nil {
		c.Close()
		return nil, err
	}
	return conn, nil
}

// Write sends one message.
func (c *Conn) Write(m any) error {
	return c.WriteRaw(Encode(m))
}

// WriteRaw sends one already-encoded line.
func (c *Conn) WriteRaw(line []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	buf := make([]byte, 0, len(line)+1)
	buf = append(buf, line...)
	buf = append(buf, '\n')
	_, err := c.c.Write(buf)
	return err
}

// ReadLine returns the next non-empty line, without its newline.
func (c *Conn) ReadLine() ([]byte, error) {
	for {
		line, err := c.r.ReadBytes('\n')
		trimmed := trimSpace(line)
		if len(trimmed) > 0 {
			return trimmed, nil
		}
		if err != nil {
			return nil, err
		}
	}
}

// Close closes the connection.
func (c *Conn) Close() error { return c.c.Close() }

// Raw is the underlying connection.
func (c *Conn) Raw() net.Conn { return c.c }

func trimSpace(b []byte) []byte {
	start, end := 0, len(b)
	for start < end && isSpace(b[start]) {
		start++
	}
	for end > start && isSpace(b[end-1]) {
		end--
	}
	return b[start:end]
}

func isSpace(c byte) bool { return c == ' ' || c == '\n' || c == '\r' || c == '\t' }

type byteReader struct {
	b []byte
	i int
}

func (r *byteReader) Read(p []byte) (int, error) {
	if r.i >= len(r.b) {
		return 0, io.EOF
	}
	n := copy(p, r.b[r.i:])
	r.i += n
	return n, nil
}

func bytesReader(b []byte) io.Reader { return &byteReader{b: b} }

// RPCError is a JSON-RPC error as a Go error.
type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *RPCError) Error() string { return fmt.Sprintf("%s (%d)", e.Message, e.Code) }

// ErrorOf reads a response's error, if it has one.
func ErrorOf(m Msg) *RPCError {
	e, ok := m["error"].(map[string]any)
	if !ok {
		return nil
	}
	out := &RPCError{Code: InternalError, Message: "error"}
	switch c := e["code"].(type) {
	case json.Number:
		if n, err := c.Int64(); err == nil {
			out.Code = int(n)
		}
	case float64:
		out.Code = int(c)
	case int:
		out.Code = c
	}
	if s, ok := e["message"].(string); ok {
		out.Message = s
	}
	return out
}
