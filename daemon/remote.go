package daemon

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/adrum/mcp-hub/config"
	"github.com/adrum/mcp-hub/protocol"
)

// A remote server, over MCP's Streamable HTTP transport. It stands in for a
// child's stdin: each line the supervisor writes is POSTed, and what comes
// back (a JSON reply, or a stream of server-sent events) is handed to the
// same reader path a child's stdout feeds. A GET stream, when the server
// offers one, carries its own notifications and requests.

var remoteClient = &http.Client{}

type remoteConn struct {
	url     string
	headers map[string]string
	deliver func([]byte)
	lost    func(why string)
	// auth gives the bearer token from the server's sign-in ("" for none);
	// force renews it unless it's no longer used. nil when the config sets
	// the Authorization header itself.
	auth func(force bool, used string) (string, error)
	// loginHint says how to sign in, in the app's words.
	loginHint string
	// signedIn reports how the sign-in went: true on a request it allowed,
	// false (with why) when the server wants one.
	signedIn func(ok bool, why string)

	mu       sync.Mutex
	session  string
	protocol string
	// inflight cancels a request's HTTP exchange by its JSON-RPC id: on
	// 2026-07-28 closing the stream is how a request is cancelled.
	inflight map[string]context.CancelFunc
	closed   atomic.Bool
	listen   sync.Once
	cancel   context.CancelFunc
	ctx      context.Context
}

// openRemote connects the supervisor to a remote server. Nothing goes over
// the wire until the handshake's first request.
func (s *Server) openRemote(gen uint64, spec config.Server) error {
	ctx, cancel := context.WithCancel(context.Background())
	c := &remoteConn{
		url: spec.URL, headers: spec.Headers, ctx: ctx, cancel: cancel,
		deliver: func(b []byte) { s.onLine(gen, b) },
		lost:    func(why string) { s.onExit(gen, why) },
	}
	if !hasHeader(spec.Headers, "Authorization") {
		c.auth = s.bearer
		c.signedIn = s.setSignedIn
	}
	app, command := s.hub.opts.AppName, s.hub.opts.Command
	if app == "" {
		app = "MCP Hub"
	}
	if command == "" {
		command = "mcp-hub"
	}
	c.loginHint = fmt.Sprintf("use Sign In in %s, or run `%s servers login %s`", app, command, s.Name)
	s.mu.Lock()
	if s.generation != gen || s.phase != phaseStarting {
		s.mu.Unlock()
		cancel()
		return fmt.Errorf("stopped while starting")
	}
	s.live, s.startedAt = gen, time.Now()
	s.mu.Unlock()
	s.writeMu.Lock()
	s.writer, s.writeGen = c, gen
	s.writeMu.Unlock()
	logf("[%s] connecting to %s", s.Name, spec.URL)
	return nil
}

// modernHeaders are what 2026-07-28 wants on a POST: the version from the
// body's _meta, and the method and name mirrored into headers.
func modernHeaders(req *http.Request, msg map[string]any) bool {
	params, _ := msg["params"].(map[string]any)
	meta, _ := params["_meta"].(map[string]any)
	v, _ := meta[metaVersion].(string)
	if v != ModernVersion {
		return false
	}
	req.Header.Set("MCP-Protocol-Version", v)
	if m, ok := msg["method"].(string); ok {
		req.Header.Set("Mcp-Method", m)
	}
	name, _ := params["name"].(string)
	if name == "" {
		name, _ = params["uri"].(string)
	}
	if name != "" {
		req.Header.Set("Mcp-Name", headerValue(name))
	}
	return true
}

// headerValue is a header-safe value: as is when it's plain visible
// ASCII, else the =?base64?…?= form.
func headerValue(s string) string {
	safe := s == strings.TrimSpace(s)
	for i := 0; i < len(s) && safe; i++ {
		if c := s[i]; c != ' ' && (c < 0x21 || c > 0x7e) {
			safe = false
		}
	}
	if safe {
		return s
	}
	return "=?base64?" + base64.StdEncoding.EncodeToString([]byte(s)) + "?="
}

func (c *remoteConn) request(ctx context.Context, method string, body []byte, accept string) (*http.Request, error) {
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.url, r)
	if err != nil {
		return nil, err
	}
	for k, v := range c.headers {
		req.Header.Set(k, v)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("User-Agent", "mcp-hub")
	if c.auth != nil {
		if tok, _ := c.auth(false, ""); tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
	}
	c.mu.Lock()
	if c.session != "" {
		req.Header.Set("Mcp-Session-Id", c.session)
	}
	if c.protocol != "" {
		req.Header.Set("MCP-Protocol-Version", c.protocol)
	}
	c.mu.Unlock()
	return req, nil
}

// Write sends one message (one line from the supervisor).
func (c *remoteConn) Write(p []byte) (int, error) {
	if c.closed.Load() {
		return 0, io.ErrClosedPipe
	}
	line := append([]byte(nil), bytes.TrimSpace(p)...)
	go c.post(line)
	return len(p), nil
}

func (c *remoteConn) post(line []byte) {
	v, _ := protocol.Decode(line)
	msg, _ := v.(map[string]any)
	kind, method, id := protocol.Classify(msg)
	modern := isModernMessage(msg)
	if modern && method == "notifications/cancelled" {
		// On 2026-07-28 a request is cancelled by closing its stream.
		if p := protocol.Params(msg); p != nil {
			c.cancelRequest(protocol.IDKey(p["requestId"]))
		}
		return
	}
	ctx := c.ctx
	if modern && kind == protocol.KindRequest {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(c.ctx)
		key := protocol.IDKey(id)
		c.mu.Lock()
		if c.inflight == nil {
			c.inflight = map[string]context.CancelFunc{}
		}
		c.inflight[key] = cancel
		c.mu.Unlock()
		defer func() {
			c.mu.Lock()
			delete(c.inflight, key)
			c.mu.Unlock()
			cancel()
		}()
	}
	fail := func(why string) {
		if kind == protocol.KindRequest {
			c.deliver(protocol.Encode(protocol.Error(id, protocol.InternalError, why)))
		}
	}
	do := func() (*http.Request, *http.Response, error) {
		req, err := c.request(ctx, http.MethodPost, line, "application/json, text/event-stream")
		if err != nil {
			return nil, nil, err
		}
		if modern {
			modernHeaders(req, msg)
			req.Header.Del("Mcp-Session-Id")
		}
		res, err := remoteClient.Do(req)
		if err != nil && !c.closed.Load() {
			err = fmt.Errorf("can't reach %s: %v", c.url, err)
		}
		return req, res, err
	}
	req, res, err := do()
	if err != nil {
		if !c.closed.Load() && ctx.Err() == nil {
			fail(err.Error())
		}
		return
	}
	// A refused token is renewed once and the request sent again.
	if res.StatusCode == http.StatusUnauthorized && c.auth != nil {
		used := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
		tok, aerr := c.auth(true, used)
		if tok != "" && aerr == nil {
			res.Body.Close()
			if req, res, err = do(); err != nil {
				fail(err.Error())
				return
			}
		}
		if res.StatusCode == http.StatusUnauthorized {
			res.Body.Close()
			why := "it needs you to sign in"
			if aerr != nil {
				why = aerr.Error()
			}
			c.signedIn(false, why)
			fail(fmt.Sprintf("%s needs a sign-in (%s): %s", c.url, why, c.loginHint))
			return
		}
	}
	defer res.Body.Close()
	if res.StatusCode < 300 && c.signedIn != nil && req.Header.Get("Authorization") != "" {
		c.signedIn(true, "")
	}
	if sid := res.Header.Get("Mcp-Session-Id"); sid != "" {
		c.mu.Lock()
		c.session = sid
		c.mu.Unlock()
	}
	switch {
	case res.StatusCode == http.StatusNotFound && method != "initialize" && c.hasSession():
		// The server forgot the session: start again, as after a crash.
		c.lost("the remote session expired")
		return
	case res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden:
		fail(fmt.Sprintf("%s refused the hub (HTTP %d): check the API key header it needs", c.url, res.StatusCode))
		return
	case res.StatusCode == http.StatusAccepted:
		return
	case res.StatusCode >= 300:
		b, _ := io.ReadAll(io.LimitReader(res.Body, 64*1024))
		// A JSON-RPC error in the body (2026-07-28 answers unsupported
		// versions and unknown methods this way) goes through as it is.
		if v, err := protocol.Decode(b); err == nil && kind == protocol.KindRequest {
			if m, ok := v.(map[string]any); ok && m["error"] != nil {
				m["id"] = id
				c.deliver(protocol.Encode(m))
				return
			}
		}
		if len(b) > 512 {
			b = b[:512]
		}
		fail(fmt.Sprintf("%s answered HTTP %d: %s", c.url, res.StatusCode, strings.TrimSpace(string(b))))
		return
	}
	if strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream") {
		c.readEvents(res.Body, method == "initialize")
		return
	}
	b, err := io.ReadAll(res.Body)
	if err != nil {
		fail(err.Error())
		return
	}
	if len(bytes.TrimSpace(b)) > 0 {
		c.receive(b, method == "initialize")
	}
}

func (c *remoteConn) hasSession() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.session != ""
}

// receive hands a reply to the supervisor; after initialize's, it notes the
// protocol version and opens the server's own stream.
func (c *remoteConn) receive(b []byte, initialize bool) {
	if initialize {
		var r struct {
			Result struct {
				ProtocolVersion string `json:"protocolVersion"`
			} `json:"result"`
		}
		if json.Unmarshal(b, &r) == nil && r.Result.ProtocolVersion != "" {
			c.mu.Lock()
			c.protocol = r.Result.ProtocolVersion
			c.mu.Unlock()
			c.listen.Do(func() { go c.listenLoop() })
		}
	}
	c.deliver(b)
}

// readEvents passes each server-sent event's data on.
func (c *remoteConn) readEvents(r io.Reader, initialize bool) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 16*1024*1024)
	var data []string
	for sc.Scan() {
		line := sc.Text()
		switch {
		case line == "":
			if len(data) > 0 {
				c.receive([]byte(strings.Join(data, "\n")), initialize)
				data = nil
			}
		case strings.HasPrefix(line, "data:"):
			data = append(data, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		}
	}
	if len(data) > 0 {
		c.receive([]byte(strings.Join(data, "\n")), initialize)
	}
}

// listenLoop keeps a GET stream open for the server's own messages (list
// changes, requests), when it offers one.
func (c *remoteConn) listenLoop() {
	for failures := 0; failures < 5 && !c.closed.Load(); {
		req, err := c.request(c.ctx, http.MethodGet, nil, "text/event-stream")
		if err != nil {
			return
		}
		res, err := remoteClient.Do(req)
		if err != nil {
			failures++
			time.Sleep(time.Duration(failures) * 2 * time.Second)
			continue
		}
		if res.StatusCode != http.StatusOK || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream") {
			res.Body.Close()
			return // no stream offered (405, say)
		}
		c.readEvents(res.Body, false)
		res.Body.Close()
		failures = 0
	}
}

// Close ends the session (the supervisor stopped the server).
func (c *remoteConn) Close() error {
	if c.closed.Swap(true) {
		return nil
	}
	c.cancel()
	if c.hasSession() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if req, err := c.request(ctx, http.MethodDelete, nil, "application/json"); err == nil {
			if res, err := remoteClient.Do(req); err == nil {
				res.Body.Close()
			}
		}
	}
	return nil
}

func hasHeader(h map[string]string, name string) bool {
	for k := range h {
		if strings.EqualFold(k, name) {
			return true
		}
	}
	return false
}

// isModernMessage: the message carries the 2026-07-28 version in _meta.
func isModernMessage(msg map[string]any) bool {
	params, _ := msg["params"].(map[string]any)
	meta, _ := params["_meta"].(map[string]any)
	v, _ := meta[metaVersion].(string)
	return v == ModernVersion
}

func (c *remoteConn) cancelRequest(key string) {
	c.mu.Lock()
	cancel := c.inflight[key]
	c.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}
