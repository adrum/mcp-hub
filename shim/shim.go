// Package shim is what an agent runs as its MCP server: it relays stdio to
// the hub over the hub's socket, starting the hub when none answers.
//
// If the hub restarts, the shim reconnects, replays initialize, and fails
// the calls that were in flight, so the agent's session carries on.
package shim

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"github.com/austindrummond/mcp-hub/protocol"
)

const replayID = "mcp-hub-relay-initialize"

// Options configure the shim.
type Options struct {
	Socket string
	// StartHub starts a hub in the background when none answers.
	StartHub func() error
	// Hint is added to errors (e.g. "Check `mcp-hub status`.").
	Hint string
	In   io.Reader
	Out  io.Writer
}

func context() map[string]any {
	ctx := map[string]any{"pid": os.Getpid(), "ppid": os.Getppid()}
	if cwd, err := os.Getwd(); err == nil {
		ctx["cwd"] = cwd
	}
	return ctx
}

func connect(o Options) (*protocol.Conn, error) {
	if c, err := protocol.Dial(o.Socket, protocol.ChannelMCP, context()); err == nil {
		return c, nil
	}
	if o.StartHub != nil {
		if err := o.StartHub(); err != nil {
			return nil, fmt.Errorf("can't start the mcp-hub daemon: %v", err)
		}
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		c, err := protocol.Dial(o.Socket, protocol.ChannelMCP, context())
		if err == nil {
			return c, nil
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("can't reach the mcp-hub daemon at %s: %v", o.Socket, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

type writer struct {
	mu sync.Mutex
	w  io.Writer
}

func (w *writer) line(b []byte) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	_, err := w.w.Write(append(append([]byte{}, b...), '\n'))
	return err == nil
}

// Run relays until the agent closes stdin.
func Run(o Options) error {
	if o.In == nil {
		o.In = os.Stdin
	}
	if o.Out == nil {
		o.Out = os.Stdout
	}
	out := &writer{w: o.Out}
	lines := make(chan []byte, 64)
	go func() {
		r := bufio.NewReaderSize(o.In, 256*1024)
		for {
			b, err := r.ReadBytes('\n')
			if t := trim(b); len(t) > 0 {
				lines <- t
			}
			if err != nil {
				close(lines)
				return
			}
		}
	}()
	var initialize []byte
	inFlight := map[string]any{} // id key -> id
	first := true
	for {
		conn, err := connect(o)
		if err != nil {
			// Answer whatever is waiting, then try again for the next one.
			fmt.Fprintf(os.Stderr, "mcp-hub: %v\n", err)
			b, ok := <-lines
			if !ok {
				return nil
			}
			if m, _ := decode(b); m != nil {
				if kind, _, id := protocol.Classify(m); kind == protocol.KindRequest {
					out.line(protocol.Encode(protocol.Error(id, protocol.InternalError, fmt.Sprintf("%v. %s", err, o.Hint))))
				}
			}
			continue
		}
		if !first {
			// A new hub session: re-run initialize, and fail what was lost.
			if initialize != nil {
				if m, _ := decode(initialize); m != nil {
					m["id"] = replayID
					conn.Write(m)
					conn.Write(protocol.Notification("notifications/initialized", map[string]any{}))
				}
			}
			for k, id := range inFlight {
				out.line(protocol.Encode(protocol.Error(id, protocol.InternalError, "the mcp-hub daemon restarted while this ran; retry the call")))
				delete(inFlight, k)
			}
		}
		first = false
		if done := relay(conn, lines, out, &initialize, inFlight); done {
			conn.Close()
			return nil
		}
		conn.Close()
	}
}

func decode(b []byte) (map[string]any, error) {
	v, err := protocol.Decode(b)
	m, _ := v.(map[string]any)
	return m, err
}

// relay runs one hub connection. It reports true when the agent is done.
func relay(conn *protocol.Conn, lines <-chan []byte, out *writer, initialize *[]byte, inFlight map[string]any) bool {
	hub := make(chan []byte, 64)
	go func() {
		defer close(hub)
		for {
			b, err := conn.ReadLine()
			if err != nil {
				return
			}
			hub <- b
		}
	}()
	var mu sync.Mutex
	for {
		select {
		case b, ok := <-lines:
			if !ok {
				return true
			}
			if m, _ := decode(b); m != nil {
				if kind, method, id := protocol.Classify(m); kind == protocol.KindRequest {
					if method == "initialize" {
						*initialize = b
					}
					mu.Lock()
					inFlight[protocol.IDKey(id)] = id
					mu.Unlock()
				}
			}
			if err := conn.WriteRaw(b); err != nil {
				return false
			}
		case b, ok := <-hub:
			if !ok {
				return false
			}
			if m, _ := decode(b); m != nil {
				if kind, _, id := protocol.Classify(m); kind == protocol.KindResponse {
					if id == replayID {
						continue
					}
					mu.Lock()
					delete(inFlight, protocol.IDKey(id))
					mu.Unlock()
				}
			}
			if !out.line(b) {
				return true
			}
		}
	}
}

func trim(b []byte) []byte {
	for len(b) > 0 && (b[len(b)-1] == '\n' || b[len(b)-1] == '\r' || b[len(b)-1] == ' ') {
		b = b[:len(b)-1]
	}
	for len(b) > 0 && (b[0] == ' ' || b[0] == '\t') {
		b = b[1:]
	}
	return b
}
