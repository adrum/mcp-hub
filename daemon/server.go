package daemon

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/adrum/mcp-hub/config"
	"github.com/adrum/mcp-hub/internal/proc"
	"github.com/adrum/mcp-hub/protocol"
)

// The supervisor for one configured server: starts it as a child over stdio
// (newline-delimited JSON-RPC), runs the MCP handshake once, and shares it
// across sessions.
//
//   - Calls from sessions get fresh numeric ids on the way in, so calls
//     from many sessions never collide; replies get the session's id back.
//     Progress tokens are rewritten the same way.
//   - A crash fails the calls in flight and restarts the server after an
//     exponential backoff. After MaxRestarts crashes in a row it stays down
//     until the next call.
//   - It stops after its idle timeout with nothing in flight.
//   - Each child leads its own process group, so stopping it also stops
//     what a wrapper like npx or uv run started.

const (
	BackoffBase = 500 * time.Millisecond
	BackoffMax  = 30 * time.Second
	// MaxRestarts is how many crashes in a row the hub restarts on its own.
	MaxRestarts = 6
	// stableAfter: a child that ran this long before crashing starts a
	// fresh backoff.
	stableAfter  = 60 * time.Second
	startTimeout = 60 * time.Second
	// readyWait is how long a call waits for a server that's starting or
	// backing off.
	readyWait = 90 * time.Second
	stopGrace = 3 * time.Second
	// childProtocol is the MCP version the hub speaks to its servers.
	childProtocol = "2025-06-18"
	readTimeout   = 120 * time.Second
)

// Backoff is the delay before restart number crashes.
func Backoff(crashes int) time.Duration {
	shift := min(max(crashes-1, 0), 16)
	return min(BackoffBase*time.Duration(1<<shift), BackoffMax)
}

type phase int

const (
	phaseStopped phase = iota
	phaseStarting
	phaseRunning
	phaseBackoff
	phaseFailed
)

type rpcResult struct {
	result map[string]any
	err    *protocol.RPCError
}

type pending struct {
	// A session's request (tools/call, or a task request): the reply goes
	// straight back to it.
	call   bool
	method string
	// params as sent, to retry after input_required.
	params map[string]any
	// listen is the subscriptions/listen stream (its reply only ends it).
	listen  bool
	session int64
	origID  any
	token   string
	// The hub's own request (initialize, tools/list, a skill read).
	internal chan rpcResult
}

type progressTarget struct {
	session int64
	token   any
}

// Server supervises one configured server.
type Server struct {
	Name     string
	hub      *Hub
	cacheDir string

	mu           sync.Mutex
	changed      chan struct{}
	spec         config.Server
	info         *Entry
	phase        phase
	backoffUntil time.Time
	generation   uint64
	live         uint64 // the generation whose child is alive; 0 for none
	cmd          *exec.Cmd
	exited       chan struct{} // closed when cmd has been waited for
	pid          int
	startedAt    time.Time
	nextID       int64
	pending      map[int64]*pending
	progress     map[string]progressTarget
	lastUsed     time.Time
	lastCall     int64
	crashes      int
	restarts     int
	lastError    string
	users        map[int64]bool
	priming      bool
	primeFailed  bool
	// modern: it speaks 2026-07-28 (see modern.go); probeKilled: it died
	// when probed, so it starts with initialize.
	modern      atomic.Bool
	probeKilled bool
	listenID    int64
	// auth is the sign-in state of a remote server that needs OAuth.
	auth   string
	authMu sync.Mutex
	// An instance (see instances.go) has its configured server as parent,
	// its key, folder and (per session) session; a configured server has
	// its instances.
	parent    *Server
	key       string
	root      string
	session   int64
	instMu    sync.Mutex
	instances map[string]*Server

	writeMu  sync.Mutex
	writer   io.WriteCloser
	writeGen uint64
}

type launchSpec struct{ cwd, pathEnv string }

func launchOf(s config.Server) launchSpec {
	l := launchSpec{cwd: s.Cwd, pathEnv: s.Env["PATH"]}
	if l.cwd == "" {
		l.cwd = config.Home()
	} else {
		l.cwd = config.Expand(l.cwd, config.Home())
	}
	if l.pathEnv == "" {
		l.pathEnv = config.ChildPath()
	}
	return l
}

func newServer(spec config.Server, hub *Hub, cacheDir string) *Server {
	l := launchOf(spec)
	return &Server{
		Name: spec.Name, hub: hub, cacheDir: cacheDir,
		changed: make(chan struct{}), spec: spec,
		info:     loadValidCache(cacheDir, spec.Name, fingerprint(spec, l.cwd, l.pathEnv)),
		nextID:   1,
		pending:  map[int64]*pending{},
		progress: map[string]progressTarget{},
		lastUsed: time.Now(),
		users:    map[int64]bool{},
	}
}

// notify wakes everyone waiting on a state change. Call with mu held.
func (s *Server) notify() {
	close(s.changed)
	s.changed = make(chan struct{})
}

// Spec is the server's config entry.
func (s *Server) Spec() config.Server {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.spec
}

// Enabled is the entry's enabled flag.
func (s *Server) Enabled() bool { return s.Spec().Enabled }

// Info is the tools entry (live or cached) when there's a valid one.
func (s *Server) Info() *Entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.info
}

// PID of the running child, or 0.
func (s *Server) PID() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pid
}

// readyForCatalog is true when the catalog needn't wait for this server:
// it has tools to show, or getting them failed, or it's disabled.
func (s *Server) readyForCatalog() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.spec.Enabled || s.info != nil || s.primeFailed
}

func sameSpec(a, b config.Server) bool {
	return config.SameLaunch(a, b) && a.Enabled == b.Enabled && a.Mode == b.Mode && a.IdleTimeoutSecs == b.IdleTimeoutSecs &&
		a.Bundle == b.Bundle && a.Unprefixed == b.Unprefixed && a.Builtin == b.Builtin
}

// setSpec applies an edited entry: restart with the new command line if it
// changed, and drop a cache entry that no longer matches.
func (s *Server) setSpec(spec config.Server) {
	old := s.Spec()
	if sameSpec(old, spec) {
		return
	}
	s.stopInstances("its config entry changed")
	if !config.SameLaunch(old, spec) || !spec.Enabled {
		why := "its config entry changed"
		if !spec.Enabled {
			why = "it was turned off"
		}
		s.stop(why, false)
	}
	l := launchOf(spec)
	fp := fingerprint(spec, l.cwd, l.pathEnv)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.spec = spec
	if s.info == nil || s.info.Fingerprint != fp {
		s.info = loadValidCache(s.cacheDir, s.Name, fp)
	}
	s.primeFailed = false
	s.crashes = 0
	if s.phase == phaseFailed {
		s.phase = phaseStopped
	}
	s.notify()
}

// prime starts the server in the background to learn its tools, unless
// it's already starting or known.
func (s *Server) prime() {
	s.mu.Lock()
	if !s.spec.Enabled || s.info != nil || s.priming || s.primeFailed {
		s.mu.Unlock()
		return
	}
	s.priming = true
	s.mu.Unlock()
	go func() {
		err := s.ensureRunning()
		s.mu.Lock()
		s.priming = false
		if err != nil {
			s.primeFailed = true
		}
		s.notify()
		s.mu.Unlock()
		if err != nil {
			logf("[%s] couldn't list its tools: %v", s.Name, err)
		}
		s.hub.rebuildCatalog()
	}()
}

// ensureRunning waits until the server runs, starting it if needed.
func (s *Server) ensureRunning() error {
	deadline := time.Now().Add(readyWait)
	s.mu.Lock()
	if !s.spec.Enabled {
		s.mu.Unlock()
		return fmt.Errorf("%s is turned off in %s", s.Name, s.hub.opts.appName())
	}
	for {
		now := time.Now()
		switch {
		case s.phase == phaseRunning:
			s.mu.Unlock()
			return nil
		case s.phase == phaseStopped || s.phase == phaseFailed:
		case s.phase == phaseBackoff && !now.Before(s.backoffUntil):
		default:
			if !now.Before(deadline) {
				last := ""
				if s.lastError != "" {
					last = " (last error: " + s.lastError + ")"
				}
				s.mu.Unlock()
				return fmt.Errorf("%s didn't come up within %d s%s", s.Name, int(readyWait.Seconds()), last)
			}
			wake := deadline
			if s.phase == phaseBackoff && s.backoffUntil.Before(wake) {
				wake = s.backoffUntil
			}
			ch := s.changed
			s.mu.Unlock()
			t := time.NewTimer(max(time.Until(wake), time.Millisecond))
			select {
			case <-ch:
			case <-t.C:
			}
			t.Stop()
			s.mu.Lock()
			continue
		}
		break
	}
	s.phase = phaseStarting
	s.generation++
	gen := s.generation
	s.notify()
	s.mu.Unlock()
	if err := s.start(gen); err != nil {
		s.failStart(gen, err.Error())
		return fmt.Errorf("%s failed to start: %v", s.Name, err)
	}
	return nil
}

func (s *Server) start(gen uint64) error {
	spec := s.Spec()
	l := launchOf(spec)
	if spec.URL != "" {
		if err := s.openRemote(gen, spec); err != nil {
			return err
		}
	} else if err := s.openProcess(gen, spec, l); err != nil {
		return err
	}

	// A modern (2026-07-28) server answers server/discover and needs no
	// handshake; an older one gets initialize.
	var init map[string]any
	var late func() map[string]any
	s.modern.Store(false)
	if !s.knownLegacy() {
		d, l, err := s.probe(gen)
		if err != nil {
			return err
		}
		late = l
		if d != nil {
			init = initFromDiscover(d)
			s.modern.Store(true)
		}
	}
	if init == nil {
		var rerr *protocol.RPCError
		init, rerr = s.request(gen, "initialize", map[string]any{
			"protocolVersion": childProtocol,
			// No roots: a shared server has no single project. Sampling and
			// elicitation go to the session whose call is running. MCP Apps
			// is declared so servers offer their UI; clients that don't
			// render it are shielded by the hub (see apps.go).
			"capabilities": s.clientCapabilities(),
			"clientInfo":   s.clientInfo(),
		}, startTimeout)
		var lateDiscover map[string]any
		if late != nil {
			lateDiscover = late()
		}
		switch {
		case rerr != nil && lateDiscover != nil:
			// Only slow: it took server/discover as its start.
			logf("[%s] answered server/discover late; using MCP %s", s.Name, ModernVersion)
			init = initFromDiscover(lateDiscover)
			s.modern.Store(true)
		case rerr != nil:
			return errors.New(rerr.Message)
		default:
			if err := s.send(gen, protocol.Notification("notifications/initialized", map[string]any{})); err != nil {
				return err
			}
		}
	}
	tools, rerr := s.pages(gen, "tools/list", "tools", nil, startTimeout)
	if rerr != nil {
		return errors.New(rerr.Message)
	}
	caps, _ := init["capabilities"].(map[string]any)
	skills := s.listSkills(gen, caps)
	entry := newEntry(fingerprint(spec, l.cwd, l.pathEnv), init, tools, skills)
	s.listExtras(gen, entry)
	if s.parent != nil {
		s.parent.adoptTools(entry)
	}
	if err := saveCache(s.cacheDir, s.Name, entry); err != nil {
		logf("[%s] %v", s.Name, err)
	}
	s.mu.Lock()
	s.info = entry
	if s.live != gen || s.phase != phaseStarting {
		s.mu.Unlock()
		return errors.New("exited during startup")
	}
	s.phase = phaseRunning
	s.lastUsed = time.Now()
	s.primeFailed = false
	s.notify()
	s.mu.Unlock()
	if skills != nil {
		logf("[%s] ready with %d tools and %d skills", s.Name, len(entry.Tools), len(skills))
	} else {
		logf("[%s] ready with %d tools", s.Name, len(entry.Tools))
	}
	s.hub.rebuildCatalog()
	if s.parent == nil && s.mode() != config.ModeShared {
		// It only had to say what its tools are; sessions get their own.
		go s.stop("it runs one per "+map[string]string{config.ModePerSession: "session", config.ModePerProject: "project"}[s.mode()]+"; it only listed its tools", false)
		return nil
	}
	if s.modern.Load() {
		s.listen(gen)
	} else {
		s.hub.resubscribe(s, gen)
	}
	return nil
}

// listExtras fills in the resources, resource templates and prompts the
// server declared. A list that fails counts as empty: the tools stand on
// their own.
func (s *Server) listExtras(gen uint64, e *Entry) {
	if e.capability("resources") != nil {
		e.Resources = s.listOrEmpty(gen, "resources/list", "resources")
		e.ResourceTemplates = s.listOrEmpty(gen, "resources/templates/list", "resourceTemplates")
	}
	if e.capability("prompts") != nil {
		e.Prompts = s.listOrEmpty(gen, "prompts/list", "prompts")
	}
}

func (s *Server) listOrEmpty(gen uint64, method, key string) []any {
	items, err := s.pages(gen, method, key, nil, startTimeout)
	if err != nil {
		if err.Code != protocol.MethodNotFound {
			logf("[%s] couldn't list %s: %s", s.Name, key, err.Message)
		}
		return []any{}
	}
	return items
}

// refreshExtras: the child said its resources or prompts changed.
func (s *Server) refreshExtras(gen uint64, what string) {
	info := s.Info()
	if info == nil {
		return
	}
	fresh := &Entry{}
	if what == "resources" {
		fresh.Capabilities = map[string]any{"resources": info.capability("resources")}
	} else {
		fresh.Capabilities = map[string]any{"prompts": info.capability("prompts")}
	}
	s.listExtras(gen, fresh)
	s.mu.Lock()
	if s.info == nil || s.live != gen {
		s.mu.Unlock()
		return
	}
	e := s.info.clone()
	if what == "resources" {
		e.Resources, e.ResourceTemplates = fresh.Resources, fresh.ResourceTemplates
	} else {
		e.Prompts = fresh.Prompts
	}
	e.SavedAt = nowSecs()
	s.info = e
	s.mu.Unlock()
	if err := saveCache(s.cacheDir, s.Name, e); err != nil {
		logf("[%s] %v", s.Name, err)
	}
	logf("[%s] %s changed", s.Name, what)
	s.hub.rebuildCatalog()
}

// openProcess starts a local server and wires its stdio to the hub.
func (s *Server) openProcess(gen uint64, spec config.Server, l launchSpec) error {
	program := resolveCommand(spec.Command, l.cwd, l.pathEnv)
	if program == "" {
		program = spec.Command
	}
	cmd := exec.Command(program, spec.Args...)
	cmd.Dir = l.cwd
	env := os.Environ()
	for _, k := range config.SortedKeys(spec.Env) {
		env = append(env, k+"="+spec.Env[k])
	}
	env = append(env, "PATH="+l.pathEnv)
	cmd.Env = env
	proc.NewGroup(cmd)
	stdin, err1 := cmd.StdinPipe()
	stdout, err2 := cmd.StdoutPipe()
	stderr, err3 := cmd.StderrPipe()
	if err := errors.Join(err1, err2, err3); err != nil {
		return fmt.Errorf("no stdio pipes: %v", err)
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("can't run %s: %v", config.CommandLine(spec), err)
	}
	pid := cmd.Process.Pid
	exited := make(chan struct{})
	s.mu.Lock()
	if s.generation != gen || s.phase != phaseStarting {
		s.mu.Unlock()
		proc.SignalGroup(pid, syscall.SIGKILL)
		cmd.Wait()
		return errors.New("stopped while starting")
	}
	s.cmd, s.exited, s.pid, s.live, s.startedAt = cmd, exited, pid, gen, time.Now()
	s.mu.Unlock()
	s.writeMu.Lock()
	s.writer, s.writeGen = stdin, gen
	s.writeMu.Unlock()
	logf("[%s] started pid %d: %s", s.Name, pid, config.CommandLine(spec))

	go func() {
		r := bufio.NewReaderSize(stdout, 256*1024)
		why := "closed its stdout"
		for {
			line, err := r.ReadBytes('\n')
			if len(line) > 0 {
				s.onLine(gen, line)
			}
			if err != nil {
				if err != io.EOF {
					why = "stdout read failed: " + err.Error()
				}
				break
			}
		}
		s.onExit(gen, why)
	}()
	go func() {
		sc := bufio.NewScanner(stderr)
		sc.Buffer(make([]byte, 64*1024), 1024*1024)
		for sc.Scan() {
			logf("[%s] %s", s.Name, sc.Text())
		}
	}()
	return nil
}

// pages is every page of a list, following nextCursor.
func (s *Server) pages(gen uint64, method, key string, params map[string]any, timeout time.Duration) ([]any, *protocol.RPCError) {
	items := []any{}
	var cursor any
	seen := map[string]bool{}
	for range maxPages {
		p := map[string]any{}
		for k, v := range params {
			p[k] = v
		}
		if cursor != nil {
			p["cursor"] = cursor
		}
		page, err := s.request(gen, method, p, timeout)
		if err != nil {
			return nil, err
		}
		if list, ok := page[key].([]any); ok {
			items = append(items, list...)
		}
		cursor = page["nextCursor"]
		if cursor == nil {
			break
		}
		k := protocol.IDKey(cursor)
		if seen[k] {
			break
		}
		seen[k] = true
	}
	return items, nil
}

// listSkills is skills/list, every page, when the child declared the skills
// extension; entries a client would refuse are dropped and logged. A failed
// list counts as none: the tools stand on their own.
func (s *Server) listSkills(gen uint64, caps map[string]any) []any {
	if skillsExtension(caps) == nil {
		return nil
	}
	listed, err := s.pages(gen, "skills/list", "skills", nil, startTimeout)
	if err != nil {
		logf("[%s] couldn't list its skills: %s", s.Name, err.Message)
		return []any{}
	}
	kept, skipped := keepSkillEntries(listed)
	for _, sk := range skipped {
		logf("[%s] skipping skill %s: %s", s.Name, sk[0], sk[1])
	}
	return kept
}

// request sends the hub's own request and waits for the answer.
func (s *Server) request(gen uint64, method string, params map[string]any, timeout time.Duration) (map[string]any, *protocol.RPCError) {
	ch := make(chan rpcResult, 1)
	s.mu.Lock()
	if s.live != gen {
		s.mu.Unlock()
		return nil, internalErr(s.Name + " isn't running")
	}
	id := s.nextID
	s.nextID++
	s.pending[id] = &pending{internal: ch}
	s.mu.Unlock()
	if params == nil {
		params = map[string]any{}
	}
	if s.modern.Load() && method != "server/discover" {
		params = s.stamp(params)
	}
	if err := s.send(gen, protocol.Request(id, method, params)); err != nil {
		s.mu.Lock()
		delete(s.pending, id)
		s.mu.Unlock()
		return nil, internalErr(err.Error())
	}
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case r := <-ch:
		return r.result, r.err
	case <-t.C:
		s.mu.Lock()
		delete(s.pending, id)
		s.mu.Unlock()
		return nil, internalErr(fmt.Sprintf("%s didn't answer %s within %d s", s.Name, method, int(timeout.Seconds())))
	}
}

func internalErr(msg string) *protocol.RPCError {
	return &protocol.RPCError{Code: protocol.InternalError, Message: msg}
}

// readyGeneration starts the server if needed and counts session as using it.
func (s *Server) readyGeneration(session int64) (uint64, *protocol.RPCError) {
	for range 3 {
		if err := s.ensureRunning(); err != nil {
			return 0, internalErr(err.Error())
		}
		s.mu.Lock()
		if s.phase == phaseRunning && s.live != 0 {
			s.lastUsed = time.Now()
			s.lastCall = nowSecs()
			s.users[session] = true
			gen := s.live
			s.mu.Unlock()
			return gen, nil
		}
		s.mu.Unlock()
	}
	return 0, internalErr(s.Name + " keeps stopping; try again")
}

// requestFor runs one request for a session (a skill file or directory
// read), starting the server if needed.
func (s *Server) requestFor(session int64, method string, params map[string]any) (map[string]any, *protocol.RPCError) {
	gen, err := s.readyGeneration(session)
	if err != nil {
		return nil, err
	}
	r, rerr := s.request(gen, method, params, readTimeout)
	s.touch()
	return r, rerr
}

// pagesFor is every page of a list, for a session.
func (s *Server) pagesFor(session int64, method, key string, params map[string]any) ([]any, *protocol.RPCError) {
	gen, err := s.readyGeneration(session)
	if err != nil {
		return nil, err
	}
	r, rerr := s.pages(gen, method, key, params, readTimeout)
	s.touch()
	return r, rerr
}

func (s *Server) touch() {
	s.mu.Lock()
	s.lastUsed = time.Now()
	s.mu.Unlock()
}

// send writes one message to the child's stdin.
func (s *Server) send(gen uint64, msg any) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.writer == nil || s.writeGen != gen {
		return fmt.Errorf("%s isn't running", s.Name)
	}
	line := append(protocol.Encode(msg), '\n')
	if _, err := s.writer.Write(line); err != nil {
		return fmt.Errorf("can't write to %s: %v", s.Name, err)
	}
	return nil
}

// call runs a session's tools/call for tool. The reply reaches the session
// asynchronously; an error here means it was never sent.
func (s *Server) call(session *Session, origID any, tool string, params map[string]any) error {
	p := map[string]any{}
	for k, v := range params {
		p[k] = v
	}
	p["name"] = tool
	return s.forward(session, origID, "tools/call", p)
}

// forward sends a session's request to the server under an id of the
// hub's; the reply (however long it takes) goes back to the session, and
// requests the server makes meanwhile (elicitation, sampling) go to it.
func (s *Server) forward(session *Session, origID any, method string, params map[string]any) error {
	for range 3 {
		if err := s.ensureRunning(); err != nil {
			return err
		}
		s.mu.Lock()
		if s.phase != phaseRunning || s.live == 0 {
			s.mu.Unlock()
			continue
		}
		gen := s.live
		id := s.nextID
		s.nextID++
		p := map[string]any{}
		for k, v := range params {
			p[k] = v
		}
		token := ""
		if meta, ok := p["_meta"].(map[string]any); ok && meta["progressToken"] != nil {
			token = fmt.Sprintf("mcp-hub-%d", id)
			s.progress[token] = progressTarget{session.ID, meta["progressToken"]}
			m := map[string]any{}
			for k, v := range meta {
				m[k] = v
			}
			m["progressToken"] = token
			p["_meta"] = m
		}
		if s.parent == nil {
			p = withSessionMeta(p, session)
		}
		s.pending[id] = &pending{call: true, method: method, params: p, session: session.ID, origID: origID, token: token}
		if s.modern.Load() {
			p = s.stampFor(p, session.tasksExt.Load())
		}
		s.lastUsed = time.Now()
		s.lastCall = nowSecs()
		s.users[session.ID] = true
		s.mu.Unlock()
		s.hub.changedSoon()
		if err := s.send(gen, protocol.Request(id, method, p)); err != nil {
			s.mu.Lock()
			pd, ok := s.pending[id]
			if ok {
				delete(s.pending, id)
				delete(s.progress, pd.token)
			}
			s.mu.Unlock()
			if ok {
				return err
			}
			// The crash handler already answered the session.
		}
		return nil
	}
	return fmt.Errorf("%s keeps stopping; try again", s.Name)
}

// onlyCall is the session's one call running here, if it has exactly one.
func (s *Server) onlyCall(session int64) (int64, any, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	found, n := int64(0), 0
	var orig any
	for id, p := range s.pending {
		if p.call && p.session == session {
			found, orig = id, p.origID
			n++
		}
	}
	return found, orig, n == 1
}

// adopt moves a parked call's eventual reply to the session's retry.
func (s *Server) adopt(gen uint64, pendingID, session int64, origID any) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.pending[pendingID]
	if !ok || s.live != gen || p.session != session {
		return false
	}
	p.origID = origID
	return true
}

// cancel: the session cancelled its call origID. Tell the child, and drop
// the reply when it comes.
func (s *Server) cancel(session int64, origID any, reason any) bool {
	key := protocol.IDKey(origID)
	s.mu.Lock()
	var id int64
	found := false
	for i, p := range s.pending {
		if p.call && p.session == session && protocol.IDKey(p.origID) == key {
			id, found = i, true
			break
		}
	}
	if !found {
		s.mu.Unlock()
		return false
	}
	delete(s.progress, s.pending[id].token)
	delete(s.pending, id)
	gen := s.live
	s.mu.Unlock()
	if gen != 0 {
		params := map[string]any{"requestId": id}
		if reason != nil {
			params["reason"] = reason
		}
		s.send(gen, protocol.Notification("notifications/cancelled", params))
	}
	return true
}

// forgetSession: a session left. Cancel its calls and stop counting it.
func (s *Server) forgetSession(session int64) {
	s.mu.Lock()
	delete(s.users, session)
	var ids []int64
	for id, p := range s.pending {
		if p.call && p.session == session {
			ids = append(ids, id)
			delete(s.progress, p.token)
			delete(s.pending, id)
		}
	}
	gen := s.live
	s.mu.Unlock()
	if gen == 0 {
		return
	}
	for _, id := range ids {
		s.send(gen, protocol.Notification("notifications/cancelled", map[string]any{"requestId": id, "reason": "the session disconnected"}))
	}
}

// answer sends a session's answer to a request this child made.
func (s *Server) answer(gen uint64, msg any) { s.send(gen, msg) }

func (s *Server) onLine(gen uint64, line []byte) {
	line = []byte(strings.TrimSpace(string(line)))
	if len(line) == 0 {
		return
	}
	v, err := protocol.Decode(line)
	if err != nil {
		logf("[%s] stdout: %s", s.Name, line)
		return
	}
	switch t := v.(type) {
	case []any:
		for _, item := range t {
			if m, ok := item.(map[string]any); ok {
				s.onMessage(gen, m)
			}
		}
	case map[string]any:
		s.onMessage(gen, t)
	}
}

func asInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case json.Number:
		i, err := n.Int64()
		return i, err == nil
	case float64:
		return int64(n), n == float64(int64(n))
	case int64:
		return n, true
	case int:
		return int64(n), true
	}
	return 0, false
}

func (s *Server) onMessage(gen uint64, msg map[string]any) {
	kind, method, id := protocol.Classify(msg)
	switch kind {
	case protocol.KindResponse:
		n, ok := asInt64(id)
		if !ok {
			return
		}
		s.mu.Lock()
		if s.live != gen {
			s.mu.Unlock()
			return
		}
		p := s.pending[n]
		delete(s.pending, n)
		if p != nil {
			delete(s.progress, p.token)
		}
		s.lastUsed = time.Now()
		s.mu.Unlock()
		switch {
		case p == nil, p.listen:
			// Cancelled, or its session left; or the listen stream ended.
		case p.call:
			s.hub.changedSoon()
			if p.method == "tools/call" {
				// A task-augmented call answers with the task it created.
				r, _ := msg["result"].(map[string]any)
				task, _ := r["task"].(map[string]any)
				if id, ok := task["taskId"].(string); ok {
					s.hub.recordTask(id, s.Name, p.session)
				}
				// The 2026 tasks extension's handle is flat.
				if id, ok := r["taskId"].(string); ok && r["resultType"] == "task" {
					s.hub.recordTask(id, s.Name, p.session)
				}
			}
			sess := s.hub.session(p.session)
			if sess == nil {
				return
			}
			if r, ok := inputRequired(msg); ok && !sess.modern.Load() && slices.Contains(mrtrMethods, p.method) {
				go s.fulfill(sess, p, r)
				return
			}
			msg["id"] = p.origID
			sess.send(msg)
		default:
			if e := protocol.ErrorOf(msg); e != nil {
				p.internal <- rpcResult{err: e}
			} else if r, ok := msg["result"].(map[string]any); ok {
				p.internal <- rpcResult{result: r}
			} else {
				p.internal <- rpcResult{err: internalErr("empty reply")}
			}
		}
	case protocol.KindNotification:
		params := protocol.Params(msg)
		switch method {
		case "notifications/progress":
			tok, _ := params["progressToken"].(string)
			s.mu.Lock()
			target, ok := s.progress[tok]
			s.mu.Unlock()
			if ok {
				if sess := s.hub.session(target.session); sess != nil {
					p := map[string]any{}
					for k, v := range params {
						p[k] = v
					}
					p["progressToken"] = target.token
					msg["params"] = p
					sess.send(msg)
				}
			}
		case "notifications/tools/list_changed":
			go s.refreshTools(gen)
		case "notifications/skills/list_changed":
			go s.refreshSkills(gen)
		case "notifications/resources/list_changed":
			go s.refreshExtras(gen, "resources")
		case "notifications/prompts/list_changed":
			go s.refreshExtras(gen, "prompts")
		case "notifications/tasks/status", "notifications/tasks":
			if id, ok := params["taskId"].(string); ok {
				s.hub.taskStatus(s.Name, id, msg)
			}
		case "notifications/resources/updated":
			if uri, ok := params["uri"].(string); ok {
				s.hub.resourceUpdated(s.Name, uri, msg)
			}
		case "notifications/message":
			level, _ := params["level"].(string)
			if level == "" {
				level = "info"
			}
			data, isStr := params["data"].(string)
			if !isStr && params["data"] != nil {
				data = string(protocol.Encode(params["data"]))
			}
			logf("[%s] %s: %s", s.Name, level, data)
		case "notifications/cancelled":
			// The child gave up on a request it sent a session.
			if rid, ok := params["requestId"]; ok {
				for _, sess := range s.hub.sessions() {
					sess.cancelUpstream(s.Name, gen, rid)
				}
			}
		}
	case protocol.KindRequest:
		if method == "ping" {
			s.answer(gen, protocol.Result(id, map[string]any{}))
			return
		}
		if method == "roots/list" && s.root != "" {
			s.answer(gen, protocol.Result(id, s.rootsResult()))
			return
		}
		// Sampling, roots, elicitation: they belong to whichever session's
		// call is running here, if that's unambiguous.
		s.mu.Lock()
		owners := map[int64]bool{}
		for _, p := range s.pending {
			if p.call {
				owners[p.session] = true
			}
		}
		s.mu.Unlock()
		if len(owners) == 1 {
			for sid := range owners {
				sess := s.hub.session(sid)
				if sess == nil {
					break
				}
				if !sess.modern.Load() {
					sess.forwardRequest(s, gen, id, msg)
					return
				}
				// A modern session takes no requests: answer its call with
				// input_required, if it has just the one here.
				if pid, origID, ok := s.onlyCall(sid); ok {
					params, _ := msg["params"].(map[string]any)
					s.hub.park(s, gen, id, method, params, pid, sess, origID)
					return
				}
			}
		}
		why := "no session has a call running on this server"
		if len(owners) > 1 {
			why = "several sessions have calls running on this server"
		}
		s.answer(gen, protocol.Error(id, protocol.InternalError,
			fmt.Sprintf("%s shares this server between sessions and can't route %s: %s", s.hub.opts.appName(), method, why)))
	}
}

// refreshTools: the child said its tools changed. Fetch them again, update
// the cache, and tell the sessions.
func (s *Server) refreshTools(gen uint64) {
	tools, err := s.pages(gen, "tools/list", "tools", nil, startTimeout)
	if err != nil {
		logf("[%s] couldn't refresh its tools: %s", s.Name, err.Message)
		return
	}
	s.mu.Lock()
	if s.info == nil {
		s.mu.Unlock()
		return
	}
	e := s.info.clone()
	e.Tools, e.SavedAt = tools, nowSecs()
	s.info = e
	s.mu.Unlock()
	if err := saveCache(s.cacheDir, s.Name, e); err != nil {
		logf("[%s] %v", s.Name, err)
	}
	logf("[%s] tools changed", s.Name)
	s.hub.rebuildCatalog()
}

// refreshSkills: the child said its skills changed.
func (s *Server) refreshSkills(gen uint64) {
	info := s.Info()
	if info == nil {
		return
	}
	skills := s.listSkills(gen, info.Capabilities)
	if skills == nil {
		return
	}
	s.mu.Lock()
	if s.info == nil {
		s.mu.Unlock()
		return
	}
	e := s.info.clone()
	e.Skills, e.SavedAt = skills, nowSecs()
	s.info = e
	s.mu.Unlock()
	if err := saveCache(s.cacheDir, s.Name, e); err != nil {
		logf("[%s] %v", s.Name, err)
	}
	logf("[%s] skills changed", s.Name)
	s.hub.rebuildCatalog()
}

// recordCrash counts a crash and decides what's next: a restart after a
// delay, or none (failed). Call with mu held.
func (s *Server) recordCrash(why string) (time.Duration, bool) {
	if !s.startedAt.IsZero() && time.Since(s.startedAt) >= stableAfter {
		s.crashes = 1
	} else {
		s.crashes++
	}
	s.lastError = why
	if s.crashes > MaxRestarts {
		s.phase = phaseFailed
		return 0, false
	}
	d := Backoff(s.crashes)
	s.phase = phaseBackoff
	s.backoffUntil = time.Now().Add(d)
	s.restarts++
	return d, true
}

func (s *Server) scheduleRestart(d time.Duration, gen uint64) {
	time.AfterFunc(d, func() {
		s.mu.Lock()
		due := s.phase == phaseBackoff && s.generation == gen
		s.mu.Unlock()
		if due {
			if err := s.ensureRunning(); err != nil {
				logf("[%s] restart failed: %v", s.Name, err)
			}
		}
	})
}

// failPending answers what was waiting on a child that went away.
func (s *Server) failPending(list []*pending, message string) {
	for _, p := range list {
		switch {
		case p.listen:
			// Nobody waits on the listen stream.
		case p.call:
			sess := s.hub.session(p.session)
			if sess == nil {
				continue
			}
			if p.method == "tools/call" {
				sess.send(protocol.ToolError(p.origID, message))
			} else {
				sess.send(protocol.Error(p.origID, protocol.InternalError, message))
			}
		default:
			p.internal <- rpcResult{err: internalErr(message)}
		}
	}
}

// takeChild detaches the child and what waits on it. Call with mu held.
func (s *Server) takeChild() (*exec.Cmd, int, []*pending) {
	cmd, pid := s.cmd, s.pid
	s.cmd, s.pid, s.live = nil, 0, 0
	list := make([]*pending, 0, len(s.pending))
	for _, p := range s.pending {
		list = append(list, p)
	}
	s.pending = map[int64]*pending{}
	s.progress = map[string]progressTarget{}
	return cmd, pid, list
}

func (s *Server) dropWriter(gen uint64) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.writer != nil && s.writeGen == gen {
		s.writer.Close()
		s.writer = nil
	}
}

// reapNow kills a child that should already be gone and collects its status.
func reapNow(cmd *exec.Cmd, pid int) string {
	if pid > 0 {
		proc.SignalGroup(pid, syscall.SIGKILL)
	}
	if cmd == nil {
		return "no process"
	}
	err := cmd.Wait()
	if err == nil {
		return "exit status 0"
	}
	return err.Error()
}

// onExit: the child's stdout closed. It exited or is about to.
func (s *Server) onExit(gen uint64, why string) {
	s.mu.Lock()
	if s.live != gen {
		// Stopped on purpose, or already handled.
		s.mu.Unlock()
		return
	}
	wasStarting := s.phase == phaseStarting
	cmd, pid, list := s.takeChild()
	delay, restart := s.recordCrash(why)
	genNow := s.generation
	s.notify()
	s.mu.Unlock()
	s.dropWriter(gen)
	status := reapNow(cmd, pid)
	next := fmt.Sprintf("giving up after %d crashes in a row; the next call starts it again", MaxRestarts)
	if restart {
		next = fmt.Sprintf("restarting in %d ms", delay.Milliseconds())
	}
	what := "crashed"
	if wasStarting {
		what = "failed while starting"
	}
	logf("[%s] %s (%s; %s); %s", s.Name, what, why, status, next)
	s.failPending(list, fmt.Sprintf("%s crashed while this call ran (%s). %s is restarting it; retry the call.", s.Name, status, s.hub.opts.appName()))
	s.hub.changedSoon()
	if restart {
		s.scheduleRestart(delay, genNow)
	}
}

// failStart: a start that didn't finish. Kill what's left and count it as
// a crash.
func (s *Server) failStart(gen uint64, why string) {
	s.mu.Lock()
	if s.generation != gen || s.phase != phaseStarting {
		s.mu.Unlock()
		return
	}
	cmd, pid, list := s.takeChild()
	delay, restart := s.recordCrash(why)
	if s.auth == AuthNeeded {
		// Retrying won't help until someone signs in.
		s.phase, restart = phaseFailed, false
	}
	s.notify()
	s.mu.Unlock()
	s.dropWriter(gen)
	reapNow(cmd, pid)
	tail := "; giving up until the next call"
	if restart {
		tail = fmt.Sprintf("; retrying in %d ms", delay.Milliseconds())
	}
	logf("[%s] failed to start: %s%s", s.Name, why, tail)
	s.failPending(list, fmt.Sprintf("%s failed to start: %s", s.Name, why))
	s.hub.changedSoon()
	if restart {
		s.scheduleRestart(delay, gen)
	}
}

// stop stops the child: SIGTERM to its group, SIGKILL after a grace
// period. With wait, it returns only once the child is gone.
func (s *Server) stop(reason string, wait bool) {
	s.mu.Lock()
	switch s.phase {
	case phaseStopped:
		s.mu.Unlock()
		return
	case phaseBackoff, phaseFailed:
		s.phase = phaseStopped
		s.notify()
		s.mu.Unlock()
		return
	}
	s.phase = phaseStopped
	gen := s.live
	cmd, pid, list := s.takeChild()
	s.notify()
	s.mu.Unlock()
	if gen != 0 {
		s.dropWriter(gen)
	}
	s.failPending(list, fmt.Sprintf("%s was stopped (%s); retry the call", s.Name, reason))
	s.hub.changedSoon()
	if cmd == nil || pid == 0 {
		return
	}
	logf("[%s] stopping pid %d (%s)", s.Name, pid, reason)
	proc.SignalGroup(pid, syscall.SIGTERM)
	reap := func() {
		done := make(chan struct{})
		go func() { cmd.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(stopGrace):
		}
		// Take down anything the leader left in its group.
		proc.SignalGroup(pid, syscall.SIGKILL)
		<-done
	}
	if wait {
		reap()
	} else {
		go reap()
	}
}

// idleCheck stops the child if it has been idle for its timeout.
func (s *Server) idleCheck() {
	s.mu.Lock()
	secs := s.spec.IdleTimeoutSecs
	if secs <= 0 {
		// Unset (as for an embedding app's built-ins): the default, as the
		// config file has it.
		secs = config.DefaultIdleSecs
	}
	idle := time.Duration(secs) * time.Second
	busy := false
	for _, p := range s.pending {
		if !p.listen {
			busy = true
		}
	}
	due := s.phase == phaseRunning && !busy && time.Since(s.lastUsed) >= idle
	s.mu.Unlock()
	if due {
		s.stop(fmt.Sprintf("idle for %d s", int(idle.Seconds())), false)
	}
}

// restart stops the server; the next call starts it again.
func (s *Server) restart() {
	s.stop("restarted from the control channel", true)
	s.stopInstances("restarted from the control channel")
	s.mu.Lock()
	s.crashes, s.primeFailed = 0, false
	// A restart follows a sign-in or sign-out: forget the old verdict.
	s.auth, s.lastError = "", ""
	if s.phase == phaseFailed {
		s.phase = phaseStopped
	}
	unknown := s.info == nil
	s.notify()
	s.mu.Unlock()
	s.hub.changedSoon()
	if unknown {
		// Learn its tools now (with the new sign-in), not at the next call.
		s.prime()
	}
}

// snapshot is the server's state for reports (memory is added by the hub).
func (s *Server) snapshot() protocol.ServerState {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := protocol.ServerState{
		Name: s.Name, Command: config.CommandLine(s.spec), Enabled: s.spec.Enabled, Mode: s.spec.Mode,
		PID: s.pid, Remote: s.spec.URL != "", Sessions: len(s.users), LastCall: s.lastCall, Restarts: s.restarts,
		LastError: s.lastError, Cached: s.info != nil, IdleTimeoutSecs: s.spec.IdleTimeoutSecs,
		Builtin: s.spec.Builtin, Unprefixed: s.spec.Unprefixed, Bundle: s.spec.Bundle, Auth: s.auth,
	}
	switch {
	case !s.spec.Enabled:
		st.State = "disabled"
	case s.phase == phaseStopped:
		st.State = "stopped"
	case s.phase == phaseStarting:
		st.State = "starting"
	case s.phase == phaseRunning:
		st.State = "running"
	case s.phase == phaseBackoff:
		st.State = "backoff"
		st.BackoffMs = max(time.Until(s.backoffUntil).Milliseconds(), 0)
	case s.phase == phaseFailed:
		st.State = "failed"
	}
	for _, p := range s.pending {
		if p.call {
			st.InFlight++
		}
	}
	if s.info != nil {
		n := len(s.info.Tools)
		st.Tools = &n
		if s.info.Skills != nil {
			k := len(s.info.Skills)
			st.Skills = &k
		}
	}
	return st
}
