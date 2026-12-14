package daemon

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/adrum/mcp-hub/config"
	"github.com/adrum/mcp-hub/protocol"
)

// The hub over MCP Streamable HTTP, opt-in: one HTTP session is one hub
// session, as a shim connection is, so modes and everything else work the
// same. It listens on a unix socket (the layout's Run/http.sock, or the
// embedding app's Options.HTTPSocket) and optionally a TCP address, which
// must be loopback unless the config says public. Every request needs a
// bearer token from the tokens file beside the config; the log records
// which token opened each session. A per-project folder comes from the
// Mcp-Project-Dir header or ?cwd=.
//
// Sessions: an initialize opens one and its reply carries Mcp-Session-Id.
// Each POST's replies (and notifications while it runs) stream back as
// server-sent events; a GET holds a stream for the server's own messages;
// DELETE ends the session. A stateless (2026-07-28) client, which sends no
// initialize, shares one session per token and folder.

const httpIdle = 30 * time.Minute

// HTTPSocket is where the hub listens for HTTP on its unix socket.
func (o Options) httpSocket() string {
	if o.HTTPSocket != "" {
		return o.HTTPSocket
	}
	return filepath.Join(filepath.Dir(o.Layout.Socket), "http.sock")
}

type httpFront struct {
	hub  *Hub
	conf config.HTTPConfig
	srv  *http.Server
	lns  []net.Listener
	stop chan struct{}

	mu        sync.Mutex
	sessions  map[string]*httpSession // by Mcp-Session-Id
	stateless map[string]*httpSession // by token and folder

	tokMu    sync.Mutex
	tokMod   time.Time
	tokens   config.Tokens
	tokensAt string
}

// httpSession is a hub session's HTTP side: where its messages go.
type httpSession struct {
	id    string
	token string
	s     *Session

	mu       sync.Mutex
	waiting  map[string]chan map[string]any // a request's POST stream, by id
	streams  []chan map[string]any          // GET streams, then open POSTs
	queue    []map[string]any
	lastUsed time.Time
	open     int
}

// Write routes one of the session's messages: a reply to the POST that
// asked, anything else to a GET stream (or an open POST), else a queue the
// next GET gets.
func (hs *httpSession) Write(m any) error {
	msg, ok := m.(map[string]any)
	if !ok {
		b, _ := json.Marshal(m)
		json.Unmarshal(b, &msg)
	}
	hs.mu.Lock()
	defer hs.mu.Unlock()
	_, isReq := msg["method"]
	if id, has := msg["id"]; has && !isReq {
		key := protocol.IDKey(id)
		if ch := hs.waiting[key]; ch != nil {
			delete(hs.waiting, key)
			ch <- msg
		}
		return nil
	}
	for _, ch := range hs.streams {
		select {
		case ch <- msg:
			return nil
		default:
		}
	}
	if len(hs.queue) < 200 {
		hs.queue = append(hs.queue, msg)
	}
	return nil
}

func (hs *httpSession) touch() {
	hs.mu.Lock()
	hs.lastUsed = time.Now()
	hs.mu.Unlock()
}

// startHTTP listens as cfg says, replacing what was listening before.
func (h *Hub) applyHTTP(cfg config.HTTPConfig) {
	h.httpMu.Lock()
	defer h.httpMu.Unlock()
	if h.http != nil && h.http.conf == cfg {
		return
	}
	if h.http != nil {
		h.http.close()
		h.http = nil
	}
	if !cfg.Enabled {
		return
	}
	f, err := h.listenHTTP(cfg)
	if err != nil {
		logf("mcp-hub: can't serve HTTP: %v", err)
		return
	}
	h.http = f
}

func (h *Hub) listenHTTP(cfg config.HTTPConfig) (*httpFront, error) {
	if err := config.CheckHTTPAddr(cfg.Addr, cfg.Public); err != nil {
		return nil, err
	}
	f := &httpFront{hub: h, conf: cfg, stop: make(chan struct{}), sessions: map[string]*httpSession{}, stateless: map[string]*httpSession{},
		tokensAt: config.TokensFile(h.opts.Layout.ConfigFile)}
	var where []string
	fail := func(err error) (*httpFront, error) {
		for _, l := range f.lns {
			l.Close()
		}
		return nil, err
	}
	if !cfg.NoSocket {
		sock := h.opts.httpSocket()
		if err := PrepareDir(filepath.Dir(sock)); err != nil {
			return nil, err
		}
		os.Remove(sock)
		ln, err := net.Listen("unix", sock)
		if err != nil {
			return nil, fmt.Errorf("can't listen on %s: %w", sock, err)
		}
		os.Chmod(sock, 0o600)
		f.lns = append(f.lns, ln)
		where = append(where, sock)
	}
	addrs := []string{}
	for _, a := range []string{cfg.Addr, h.opts.HTTPAddr} {
		if a != "" && !slices.Contains(addrs, a) {
			addrs = append(addrs, a)
		}
	}
	for _, a := range addrs {
		if err := config.CheckHTTPAddr(a, cfg.Public); err != nil {
			return fail(err)
		}
		tl, err := net.Listen("tcp", a)
		if err != nil {
			return fail(fmt.Errorf("can't listen on %s: %w", a, err))
		}
		f.lns = append(f.lns, tl)
		where = append(where, tl.Addr().String())
	}
	if len(f.lns) == 0 {
		return nil, errors.New("there's nothing to listen on: the socket is off and there's no TCP address")
	}
	f.srv = &http.Server{Handler: http.HandlerFunc(f.serve), ReadHeaderTimeout: 10 * time.Second}
	for _, l := range f.lns {
		go f.srv.Serve(l)
	}
	go f.janitor()
	logf("mcp-hub: serving MCP over HTTP on %s", strings.Join(where, " and "))
	return f, nil
}

func (f *httpFront) close() {
	close(f.stop)
	f.srv.Close()
	f.mu.Lock()
	all := []*httpSession{}
	for _, hs := range f.sessions {
		all = append(all, hs)
	}
	for _, hs := range f.stateless {
		all = append(all, hs)
	}
	f.sessions, f.stateless = map[string]*httpSession{}, map[string]*httpSession{}
	f.mu.Unlock()
	for _, hs := range all {
		f.hub.endSession(hs.s)
	}
	if !f.conf.NoSocket {
		os.Remove(f.hub.opts.httpSocket())
	}
	logf("mcp-hub: stopped serving MCP over HTTP")
}

// janitor ends sessions nobody has used for a while.
func (f *httpFront) janitor() {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-f.stop:
			return
		case <-t.C:
		}
		var gone []*httpSession
		f.mu.Lock()
		for _, m := range []map[string]*httpSession{f.sessions, f.stateless} {
			for k, hs := range m {
				hs.mu.Lock()
				idle := hs.open == 0 && time.Since(hs.lastUsed) > httpIdle
				hs.mu.Unlock()
				if idle {
					delete(m, k)
					gone = append(gone, hs)
				}
			}
		}
		f.mu.Unlock()
		for _, hs := range gone {
			f.hub.endSession(hs.s)
		}
	}
}

// tokenName is the name of the token a request carries, or "".
func (f *httpFront) tokenName(r *http.Request) string {
	auth := r.Header.Get("Authorization")
	given, ok := strings.CutPrefix(auth, "Bearer ")
	if !ok || given == "" {
		return ""
	}
	f.tokMu.Lock()
	defer f.tokMu.Unlock()
	if fi, err := os.Stat(f.tokensAt); err == nil && !fi.ModTime().Equal(f.tokMod) {
		if t, err := config.LoadTokens(f.tokensAt); err == nil {
			f.tokens, f.tokMod = t, fi.ModTime()
		}
	} else if err != nil {
		f.tokens = nil
	}
	name := ""
	for n, tok := range f.tokens {
		if subtle.ConstantTimeCompare([]byte(tok), []byte(given)) == 1 {
			name = n
		}
	}
	return name
}

// projectDir is the session's folder from Mcp-Project-Dir or ?cwd=; one
// that isn't absolute is refused, not guessed at.
func projectDir(r *http.Request) (string, error) {
	dir := r.Header.Get("Mcp-Project-Dir")
	if dir == "" {
		dir = r.URL.Query().Get("cwd")
	}
	if dir == "" {
		return "", nil
	}
	if !filepath.IsAbs(dir) {
		return "", fmt.Errorf("the project folder %q must be an absolute path", dir)
	}
	return filepath.Clean(dir), nil
}

func httpError(w http.ResponseWriter, status int, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(protocol.Error(nil, code, msg))
}

func (f *httpFront) serve(w http.ResponseWriter, r *http.Request) {
	token := f.tokenName(r)
	if token == "" {
		w.Header().Set("WWW-Authenticate", fmt.Sprintf("Bearer realm=%q", f.hub.opts.appName()))
		httpError(w, http.StatusUnauthorized, protocol.InvalidRequest, "a valid bearer token is required")
		return
	}
	switch r.Method {
	case http.MethodPost:
		f.post(w, r, token)
	case http.MethodGet:
		f.get(w, r)
	case http.MethodDelete:
		f.mu.Lock()
		hs := f.sessions[r.Header.Get("Mcp-Session-Id")]
		delete(f.sessions, r.Header.Get("Mcp-Session-Id"))
		f.mu.Unlock()
		if hs == nil {
			http.NotFound(w, r)
			return
		}
		f.hub.endSession(hs.s)
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

// session finds or opens the hub session a POST belongs to.
func (f *httpFront) session(r *http.Request, token string, msgs []map[string]any) (*httpSession, bool, error) {
	if id := r.Header.Get("Mcp-Session-Id"); id != "" {
		f.mu.Lock()
		hs := f.sessions[id]
		f.mu.Unlock()
		if hs == nil || hs.token != token {
			return nil, false, errors.New("unknown session")
		}
		return hs, false, nil
	}
	initialize, modern := false, false
	for _, m := range msgs {
		if m["method"] == "initialize" {
			initialize = true
		}
		if isModernMessage(m) || m["method"] == "server/discover" {
			modern = true
		}
	}
	dir, err := projectDir(r)
	if err != nil {
		return nil, false, err
	}
	ctx := map[string]any{"cwd": dir, "via": "http", "token": token}
	newSession := func() *httpSession {
		hs := &httpSession{token: token, waiting: map[string]chan map[string]any{}, lastUsed: time.Now()}
		hs.s = f.hub.newSession(hs, ctx)
		return hs
	}
	switch {
	case initialize:
		hs := newSession()
		hs.id = newSessionToken()
		f.mu.Lock()
		f.sessions[hs.id] = hs
		f.mu.Unlock()
		logf("mcp-hub: HTTP session %d opened with token %q (folder %s)", hs.s.ID, token, dir)
		return hs, true, nil
	case modern:
		key := token + "\x00" + dir
		f.mu.Lock()
		hs := f.stateless[key]
		if hs == nil {
			hs = newSession()
			f.stateless[key] = hs
			logf("mcp-hub: HTTP session %d (stateless) opened with token %q (folder %s)", hs.s.ID, token, dir)
		}
		f.mu.Unlock()
		return hs, false, nil
	}
	return nil, false, errors.New("send initialize first, or the Mcp-Session-Id it gave")
}

func (f *httpFront) post(w http.ResponseWriter, r *http.Request, token string) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 16<<20))
	if err != nil {
		httpError(w, http.StatusBadRequest, protocol.ParseError, err.Error())
		return
	}
	v, err := protocol.Decode(body)
	if err != nil {
		httpError(w, http.StatusBadRequest, protocol.ParseError, "parse error: "+err.Error())
		return
	}
	var msgs []map[string]any
	switch t := v.(type) {
	case map[string]any:
		msgs = []map[string]any{t}
	case []any:
		for _, x := range t {
			if m, ok := x.(map[string]any); ok {
				msgs = append(msgs, m)
			}
		}
	}
	hs, opened, err := f.session(r, token, msgs)
	if err != nil {
		code := http.StatusBadRequest
		if err.Error() == "unknown session" {
			code = http.StatusNotFound
		}
		httpError(w, code, protocol.InvalidRequest, err.Error())
		return
	}
	hs.touch()
	stream := make(chan map[string]any, 64)
	var ids []any
	hs.mu.Lock()
	for _, m := range msgs {
		if _, isReq := m["method"]; isReq {
			if id, ok := m["id"]; ok {
				hs.waiting[protocol.IDKey(id)] = stream
				ids = append(ids, id)
			}
		}
	}
	if len(ids) > 0 {
		hs.streams = append(hs.streams, stream)
		hs.open++
	}
	hs.mu.Unlock()
	for _, m := range msgs {
		f.hub.handle(hs.s, m)
	}
	if len(ids) == 0 {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	defer func() {
		hs.mu.Lock()
		for _, id := range ids {
			delete(hs.waiting, protocol.IDKey(id))
		}
		hs.streams = removeStream(hs.streams, stream)
		hs.open--
		hs.lastUsed = time.Now()
		hs.mu.Unlock()
	}()
	if opened {
		w.Header().Set("Mcp-Session-Id", hs.id)
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flush(w)
	left := len(ids)
	for left > 0 {
		select {
		case m := <-stream:
			writeEvent(w, m)
			if _, isReq := m["method"]; !isReq && m["id"] != nil {
				left--
			}
		case <-r.Context().Done():
			// The client went away: what it was waiting for is cancelled.
			for _, id := range ids {
				if !f.hub.unlisten(hs.s, id) {
					f.hub.cancel(hs.s.ID, id, "the HTTP request was closed")
				}
			}
			return
		case <-f.stop:
			return
		}
	}
}

func (f *httpFront) get(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	hs := f.sessions[r.Header.Get("Mcp-Session-Id")]
	f.mu.Unlock()
	if hs == nil {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	stream := make(chan map[string]any, 64)
	hs.mu.Lock()
	queued := hs.queue
	hs.queue = nil
	hs.streams = append([]chan map[string]any{stream}, hs.streams...)
	hs.open++
	hs.mu.Unlock()
	defer func() {
		hs.mu.Lock()
		hs.streams = removeStream(hs.streams, stream)
		hs.open--
		hs.lastUsed = time.Now()
		hs.mu.Unlock()
	}()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	for _, m := range queued {
		writeEvent(w, m)
	}
	flush(w)
	keepAlive := time.NewTicker(25 * time.Second)
	defer keepAlive.Stop()
	for {
		select {
		case m := <-stream:
			writeEvent(w, m)
		case <-keepAlive.C:
			io.WriteString(w, ":\n\n")
			flush(w)
		case <-r.Context().Done():
			return
		case <-f.stop:
			return
		}
	}
}

func removeStream(list []chan map[string]any, ch chan map[string]any) []chan map[string]any {
	out := list[:0]
	for _, c := range list {
		if c != ch {
			out = append(out, c)
		}
	}
	return out
}

func writeEvent(w http.ResponseWriter, m map[string]any) {
	fmt.Fprintf(w, "event: message\ndata: %s\n\n", protocol.Encode(m))
	flush(w)
}

func flush(w http.ResponseWriter) {
	if fl, ok := w.(http.Flusher); ok {
		fl.Flush()
	}
}

// httpStatus is the HTTP front for status reports.
func (h *Hub) httpStatus() *protocol.HTTPStatus {
	h.httpMu.Lock()
	f := h.http
	h.httpMu.Unlock()
	if f == nil {
		return nil
	}
	f.mu.Lock()
	n := len(f.sessions) + len(f.stateless)
	f.mu.Unlock()
	st := &protocol.HTTPStatus{Serving: true, Addr: f.conf.Addr, Public: f.conf.Public, Sessions: n}
	if !f.conf.NoSocket {
		st.Socket = h.opts.httpSocket()
	}
	if st.Addr == "" {
		st.Addr = h.opts.HTTPAddr
	}
	return st
}
