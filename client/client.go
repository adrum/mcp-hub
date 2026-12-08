// Package client talks to a running hub over its control channel. The CLI
// uses it; so can any UI built on mcp-hub (Butler, the menu bar app).
package client

import (
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/austindrummond/mcp-hub/protocol"
)

// ErrNotRunning means no hub answers on the socket.
var ErrNotRunning = errors.New("the hub isn't running")

// Client is one control connection.
type Client struct {
	conn    *protocol.Conn
	mu      sync.Mutex
	nextID  int64
	waiting map[string]chan protocol.Msg
	events  chan struct{}
	closed  chan struct{}
}

// Dial connects to the hub's socket.
func Dial(socket string) (*Client, error) {
	conn, err := protocol.Dial(socket, protocol.ChannelControl, nil)
	if err != nil {
		return nil, fmt.Errorf("%w (%s)", ErrNotRunning, socket)
	}
	c := &Client{conn: conn, waiting: map[string]chan protocol.Msg{}, events: make(chan struct{}, 1), closed: make(chan struct{})}
	go c.read()
	return c, nil
}

func (c *Client) read() {
	defer close(c.closed)
	for {
		line, err := c.conn.ReadLine()
		if err != nil {
			c.mu.Lock()
			for k, ch := range c.waiting {
				close(ch)
				delete(c.waiting, k)
			}
			c.mu.Unlock()
			return
		}
		v, err := protocol.Decode(line)
		msg, _ := v.(map[string]any)
		if err != nil || msg == nil {
			continue
		}
		kind, method, id := protocol.Classify(msg)
		switch kind {
		case protocol.KindResponse:
			key := protocol.IDKey(id)
			c.mu.Lock()
			ch := c.waiting[key]
			delete(c.waiting, key)
			c.mu.Unlock()
			if ch != nil {
				ch <- msg
			}
		case protocol.KindNotification:
			if method == protocol.NotifyChanged {
				select {
				case c.events <- struct{}{}:
				default:
				}
			}
		}
	}
}

// Close closes the connection.
func (c *Client) Close() error { return c.conn.Close() }

// Call runs a control method and decodes its result into out (when not nil).
func (c *Client) Call(method string, params any, out any) error {
	c.mu.Lock()
	c.nextID++
	id := c.nextID
	ch := make(chan protocol.Msg, 1)
	c.waiting[protocol.IDKey(id)] = ch
	c.mu.Unlock()
	if params == nil {
		params = map[string]any{}
	}
	if err := c.conn.Write(protocol.Request(id, method, params)); err != nil {
		return fmt.Errorf("%w: %v", ErrNotRunning, err)
	}
	var msg protocol.Msg
	select {
	case m, ok := <-ch:
		if !ok {
			return fmt.Errorf("%w: the connection closed", ErrNotRunning)
		}
		msg = m
	case <-time.After(5 * time.Minute):
		return fmt.Errorf("the hub didn't answer %s", method)
	}
	if e := protocol.ErrorOf(msg); e != nil {
		return e
	}
	if out == nil {
		return nil
	}
	b, err := json.Marshal(msg["result"])
	if err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}

// Status of the hub.
func (c *Client) Status() (protocol.Status, error) {
	var s protocol.Status
	err := c.Call(protocol.MethodStatus, nil, &s)
	return s, err
}

// Servers and their live state.
func (c *Client) Servers() (protocol.ServersReport, error) {
	var r protocol.ServersReport
	err := c.Call(protocol.MethodServers, nil, &r)
	return r, err
}

// Sessions connected.
func (c *Client) Sessions() (protocol.SessionsReport, error) {
	var r protocol.SessionsReport
	err := c.Call(protocol.MethodSessions, nil, &r)
	return r, err
}

// Skills the hub serves and knows about.
func (c *Client) Skills() (protocol.SkillsReport, error) {
	var r protocol.SkillsReport
	err := c.Call(protocol.MethodSkills, nil, &r)
	return r, err
}

// Edit runs a config edit method and returns its message.
func (c *Client) Edit(method string, params any) (string, error) {
	var e protocol.Edited
	err := c.Call(method, params, &e)
	return e.Message, err
}

// Import runs an import.
func (c *Client) Import(req protocol.ImportRequest) (*protocol.ImportPlan, error) {
	var p protocol.ImportPlan
	if err := c.Call(protocol.MethodImport, req, &p); err != nil {
		return nil, err
	}
	return &p, nil
}

// Subscribe starts change events; read them from Events.
func (c *Client) Subscribe() error { return c.Call(protocol.MethodSubscribe, nil, nil) }

// Events delivers a value (coalesced) whenever the hub's state changes,
// after Subscribe.
func (c *Client) Events() <-chan struct{} { return c.events }

// Done is closed when the connection ends.
func (c *Client) Done() <-chan struct{} { return c.closed }
