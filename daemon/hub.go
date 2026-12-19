// Package daemon is the hub: one Unix socket that agent sessions (through
// the shim) and clients (the CLI, a GUI, Butler) connect to. It owns the
// configured servers, the local skill folders, and the catalog of their
// tools and skills.
//
// Embed it with Run, or run it through the CLI's `daemon` command.
package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/adrum/mcp-hub/config"
	"github.com/adrum/mcp-hub/internal/proc"
	"github.com/adrum/mcp-hub/oauth"
	"github.com/adrum/mcp-hub/protocol"
	"github.com/adrum/mcp-hub/skills"
)

// tick is how often the daemon checks the config, idle servers and skills.
const tick = 250 * time.Millisecond

// skillScanTicks: skill folders are checked every this many ticks.
const skillScanTicks = 4

// Options configure a hub.
type Options struct {
	Layout config.Layout
	// Version is reported to agents and clients.
	Version string
	// IdleExit makes Run return after this long with no sessions (0: never).
	IdleExit time.Duration
	// PrimeWait is how long initialize and tools/list wait for servers with
	// no cached tools to start and report them (default 20 s).
	PrimeWait time.Duration
	// Import is what config imports need to know about the hub.
	HubNames   []string
	AddCommand []string
	ServerName string
	// LaunchAgent, when set, reports the LaunchAgent's state for status.
	LaunchAgent func() string
	// SkillsHome is where installed skills live (default skills.DefaultHome).
	SkillsHome *skills.Home
	// AppName and Command name the app and its command in messages a user
	// sees ("MCP Hub", "mcp-hub"); an embedding app sets its own.
	AppName string
	Command string
	// BuiltinSkillFolders are folders of skills the embedding app ships
	// (Butler.app's Resources/Skills): served like configured skill folders
	// unless turned off, but not in the config file and not removable.
	BuiltinSkillFolders []string
	// Builtin are servers the embedding app supplies, such as Butler's own
	// MCP server. They run like configured servers but aren't in the config
	// file, so they can't be edited or removed there; a configured server
	// with the same name is skipped.
	Builtin []config.Server
	// BuiltinsFunc, when set, adds built-in servers that change while the
	// hub runs (an embedding app's installed components). It's called on
	// every config load and by ReloadBuiltins; servers it adds or drops
	// start or stop, and sessions stay connected.
	BuiltinsFunc func() []config.Server
	// LogToFile makes Run append the hub's log lines to Layout.LogFile, the
	// file status and config point at, instead of this process's stderr
	// (where an embedding app's own log would get them).
	LogToFile bool
	// HTTPSocket is where the hub serves MCP over HTTP when the config's
	// http section enables it (default: http.sock beside the hub's socket).
	HTTPSocket string
	// HTTPAddr, when set, is a TCP address to serve on as well (or, with
	// the config's socket turned off, instead); like the config's address,
	// it must be loopback unless the config says public.
	HTTPAddr string
	// OnStart, when set, gets the running hub (for ReloadBuiltins).
	OnStart func(*Hub)
	// Tokens keeps remote servers' OAuth sign-ins (default: the Keychain on
	// macOS, else files under the layout's data folder).
	Tokens oauth.Store
	// TakeOver: when a hub already answers on the socket, replace it rather
	// than give up. The LaunchAgent's hub does this, so a hub a shim started
	// while it was being installed hands over (it sees its socket replaced
	// and stops; sessions reconnect) instead of the LaunchAgent failing
	// over and over.
	TakeOver bool
}

// skillsHome is where installed skills live, with the config's store
// setting applied.
func (h *Hub) skillsHome() skills.Home {
	cfg := h.config()
	home := h.opts.skillsHome().WithStore(cfg.SkillsStore)
	for _, d := range cfg.AllSkillFolders() {
		home.Folders = append(home.Folders, config.Expand(d, h.opts.Layout.BaseDir()))
	}
	return home
}

// appSkillDir says whether a skill's folder is in the hub's copy of an
// app's skills, however it was reached (a link in a served folder, say).
func (h *Hub) appSkillDir(s *LocalSkill) bool {
	apps, err := filepath.EvalSymlinks(h.opts.skillsHome().XcodeSkillsDir())
	return err == nil && filepath.Dir(s.Dir) == apps
}

// appName and command are the app's names in messages users see.
func (o Options) appName() string {
	if o.AppName != "" {
		return o.AppName
	}
	return protocol.DefaultAppName
}

func (o Options) command() string {
	if o.Command != "" {
		return o.Command
	}
	return protocol.DefaultCommand
}

func (o Options) skillsHome() skills.Home {
	if o.SkillsHome != nil {
		return *o.SkillsHome
	}
	// The hub's own layout, not the default one: an app embedding the hub
	// (Butler) keeps its skills in its own store.
	return skills.HomeFor(o.Layout)
}

// Hub is a running hub.
type Hub struct {
	opts      Options
	startedAt int64

	mu         sync.Mutex
	servers    map[string]*Server
	cfg        *config.Config
	configText string
	configRead bool
	// builtinNow are the built-in servers as last evaluated.
	builtinNow []config.Server
	// http serves MCP over HTTP when the config enables it.
	httpMu     sync.Mutex
	http       *httpFront
	sessionMap map[int64]*Session
	cat        *Catalog
	catChanged chan struct{}
	lastActive time.Time
	skillDirs  []string
	local      *LocalSkills
	skillsSig  uint64
	skillsRead bool
	hist       historyState

	nextSession atomic.Int64
	ticks       atomic.Int64

	// Resource subscriptions: which sessions want updates for a URI.
	resMu   sync.Mutex
	resSubs map[resourceKey]map[int64]bool
	// Calls parked while a modern session answers an older server's
	// question, by token.
	parkMu sync.Mutex
	parked map[string]parked
	// Tasks sessions created, by task id.
	taskMu sync.Mutex
	tasks  map[string]taskOwner

	subMu   sync.Mutex
	subs    map[*protocol.Conn]bool
	dirty   bool
	flushAt *time.Timer
}

// PrepareDir creates the socket's folder (0700), or checks an existing one
// is the user's and private.
func PrepareDir(dir string) error {
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("can't create %s: %w", dir, err)
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			return err
		}
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("can't stat %s: %w", dir, err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s exists but is not a folder", dir)
	}
	return checkPrivate(dir, fi)
}

// Run serves a hub on opts.Layout.Socket until ctx is done, the hub has
// been idle for opts.IdleExit, or another hub takes the socket over. It
// stops every server before it returns.
func Run(ctx context.Context, opts Options) error {
	if opts.AppName != "" {
		config.AppName, skills.AppName = opts.AppName, opts.AppName
		SetLogName(opts.AppName)
	}
	if opts.LogToFile && opts.Layout.LogFile != "" {
		if err := os.MkdirAll(filepath.Dir(opts.Layout.LogFile), 0o700); err != nil {
			return fmt.Errorf("can't create %s: %w", filepath.Dir(opts.Layout.LogFile), err)
		}
		f, err := os.OpenFile(opts.Layout.LogFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return fmt.Errorf("can't open %s: %w", opts.Layout.LogFile, err)
		}
		prev := SetLogOutput(f)
		defer func() { SetLogOutput(prev); f.Close() }()
	}
	if opts.PrimeWait == 0 {
		opts.PrimeWait = 20 * time.Second
	}
	if opts.Version == "" {
		opts.Version = "dev"
	}
	if opts.ServerName == "" {
		opts.ServerName = "mcp-hub"
	}
	l := opts.Layout
	if err := l.Migrate(); err != nil {
		logf("mcp-hub: %v", err)
	}
	if len(l.Socket) >= 104 {
		return fmt.Errorf("the socket path %s is %d bytes; macOS allows at most 103. Use a shorter MCP_HUB_SOCKET_DIR", l.Socket, len(l.Socket))
	}
	if err := PrepareDir(filepath.Dir(l.Socket)); err != nil {
		return err
	}
	if _, err := os.Lstat(l.Socket); err == nil {
		if c, err := net.Dial("unix", l.Socket); err == nil {
			c.Close()
			if !opts.TakeOver {
				return fmt.Errorf("a hub is already running on %s", l.Socket)
			}
			logf("mcp-hub: taking %s over from the hub running there", l.Socket)
		}
		os.Remove(l.Socket)
	}
	ln, err := net.Listen("unix", l.Socket)
	if err != nil {
		return fmt.Errorf("can't listen on %s: %w", l.Socket, err)
	}
	os.Chmod(l.Socket, 0o600)
	inode := socketInode(l.Socket)
	h := &Hub{
		opts: opts, startedAt: nowSecs(), servers: map[string]*Server{}, cfg: &config.Config{},
		sessionMap: map[int64]*Session{}, resSubs: map[resourceKey]map[int64]bool{}, tasks: map[string]taskOwner{}, parked: map[string]parked{}, catChanged: make(chan struct{}), lastActive: time.Now(),
		local: &LocalSkills{Skills: map[string]*LocalSkill{}}, subs: map[*protocol.Conn]bool{},
	}
	h.cat = buildCatalog(nil, nil, h.skillDisabled, opts.appName())
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go h.serveConn(protocol.NewConn(c))
		}
	}()
	logf("mcp-hub %s (pid %d) listening on %s", opts.Version, os.Getpid(), l.Socket)
	h.reloadConfig()
	if opts.OnStart != nil {
		opts.OnStart(h)
	}
	t := time.NewTicker(tick)
	defer t.Stop()
	stop := func(why string) {
		logf("mcp-hub: %s", why)
		ln.Close()
		if socketInode(l.Socket) == inode {
			os.Remove(l.Socket)
		}
		h.shutdown()
		logf("mcp-hub: stopped")
	}
	for {
		select {
		case <-ctx.Done():
			stop("terminating")
			return nil
		case <-t.C:
		}
		// Another hub took the socket over: let it have it.
		if socketInode(l.Socket) != inode {
			logf("mcp-hub: %s was removed or replaced; stopping", l.Socket)
			ln.Close()
			h.shutdown()
			return nil
		}
		h.tick()
		if opts.IdleExit > 0 {
			h.mu.Lock()
			quiet := len(h.sessionMap) == 0 && time.Since(h.lastActive) > opts.IdleExit
			h.mu.Unlock()
			if quiet {
				stop(fmt.Sprintf("no sessions for %d s, exiting", int(opts.IdleExit.Seconds())))
				return nil
			}
		}
	}
}

func (h *Hub) touch() {
	h.mu.Lock()
	h.lastActive = time.Now()
	h.mu.Unlock()
}

func (h *Hub) server(name string) *Server {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.servers[name]
}

func (h *Hub) serverList() []*Server {
	h.mu.Lock()
	defer h.mu.Unlock()
	names := make([]string, 0, len(h.servers))
	for n := range h.servers {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]*Server, len(names))
	for i, n := range names {
		out[i] = h.servers[n]
	}
	return out
}

func (h *Hub) session(id int64) *Session {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sessionMap[id]
}

func (h *Hub) sessions() []*Session {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]*Session, 0, len(h.sessionMap))
	for _, s := range h.sessionMap {
		out = append(out, s)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].ID < out[b].ID })
	return out
}

func (h *Hub) catalog() *Catalog {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.cat
}

func (h *Hub) localSkills() *LocalSkills {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.local
}

func (h *Hub) config() *config.Config {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.cfg
}

func (h *Hub) skillDisabled(id string) bool { return h.config().SkillDisabled(id) }

// localServed says whether the hub serves a local skill: not turned off,
// and (for a managed one, in the store) on the served list.
func (h *Hub) localServed(s *LocalSkill) bool {
	cfg := h.config()
	if cfg.SkillDisabled(s.Name) {
		return false
	}
	if store := h.skillsHome().Store; store != "" && s.Root == store {
		return cfg.SkillServed(s.Name)
	}
	if h.appSkillDir(s) {
		return cfg.SkillServed(s.Name)
	}
	return true
}

// MARK: config

// reloadConfig re-reads the config; it applies it when the text changed.
func (h *Hub) reloadConfig() {
	path := h.opts.Layout.ConfigFile
	text, err := config.ReadText(path)
	if err != nil {
		logf("mcp-hub: %v", err)
		return
	}
	h.mu.Lock()
	if h.configRead && h.configText == string(text) {
		h.mu.Unlock()
		return
	}
	h.configRead, h.configText = true, string(text)
	h.mu.Unlock()
	cfg, err := config.Parse(text)
	if err != nil {
		// Keep running what we have until the file is fixed.
		logf("mcp-hub: ignoring %s: %v", path, err)
		return
	}
	logf("mcp-hub: config %s has %d server(s)", path, len(cfg.Servers))
	h.applyConfig(cfg)
}

func (h *Hub) applyConfig(cfg *config.Config) {
	builtins := append([]config.Server{}, h.opts.Builtin...)
	if h.opts.BuiltinsFunc != nil {
		builtins = append(builtins, h.opts.BuiltinsFunc()...)
	}
	h.mu.Lock()
	h.builtinNow = builtins
	h.mu.Unlock()
	cfg = withBuiltins(cfg, builtins)
	defer h.applyHTTP(cfg.HTTP)
	defer h.applyHistory(cfg.History)
	if len(h.opts.BuiltinSkillFolders) > 0 {
		c := *cfg
		c.BuiltinSkillFolders = h.opts.BuiltinSkillFolders
		cfg = &c
	}
	for _, s := range cfg.Skipped {
		logf("mcp-hub: skipping %q: %s", s.Name, s.Reason)
	}
	wanted := map[string]bool{}
	for _, s := range cfg.Servers {
		wanted[s.Name] = true
	}
	var removed []*Server
	type change struct {
		s    *Server
		spec config.Server
	}
	var changed []change
	h.opts.skillsHome().SyncXcodeSkills()
	h.mu.Lock()
	for name, s := range h.servers {
		if !wanted[name] {
			removed = append(removed, s)
			delete(h.servers, name)
		}
	}
	for _, spec := range cfg.Servers {
		if s, ok := h.servers[spec.Name]; ok {
			changed = append(changed, change{s, spec})
		} else {
			h.servers[spec.Name] = newServer(spec, h, h.opts.Layout.CacheDir)
		}
	}
	h.cfg = cfg
	// The managed skills first (only the served ones are served), then the
	// configured folders. (h.mu is held: skillsHome would deadlock.)
	var dirs []string
	if store := h.opts.skillsHome().WithStore(cfg.SkillsStore).Store; store != "" {
		if fi, err := os.Stat(store); err == nil && fi.IsDir() {
			dirs = append(dirs, store)
		}
	}
	for _, d := range cfg.AllSkillFolders() {
		if dir := config.Expand(d, h.opts.Layout.BaseDir()); !slices.Contains(dirs, dir) {
			dirs = append(dirs, dir)
		}
	}
	// Last, so a skill of the person's own wins over an app's.
	if apps := h.opts.skillsHome().XcodeSkillsDir(); apps != "" && isDir(apps) {
		dirs = append(dirs, apps)
	}
	if !equalStrings(dirs, h.skillDirs) {
		h.skillDirs = dirs
		h.skillsRead = false
	}
	h.mu.Unlock()
	h.rescanSkills()
	for _, s := range removed {
		logf("[%s] removed from the config", s.Name)
		s.stop("removed from the config", false)
		s.stopInstances("removed from the config")
	}
	for _, c := range changed {
		c.s.setSpec(c.spec)
	}
	h.rebuildCatalog()
	// Connected sessions should see new servers' tools soon.
	h.mu.Lock()
	anyone := len(h.sessionMap) > 0
	h.mu.Unlock()
	if anyone {
		for _, s := range h.serverList() {
			s.prime()
		}
	}
	h.changedSoon()
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// rescanSkills re-reads the skill folders when they changed (or were never
// read). It reports whether the skills found changed.
func (h *Hub) rescanSkills() bool {
	h.mu.Lock()
	dirs := h.skillDirs
	read := h.skillsRead
	last := h.skillsSig
	h.mu.Unlock()
	sig := skillsSignature(dirs)
	if read && sig == last {
		return false
	}
	found := scanSkills(dirs)
	h.mu.Lock()
	h.skillsSig, h.skillsRead = sig, true
	same := h.local.equal(found)
	if !same {
		h.local = found
	}
	h.mu.Unlock()
	if !same && len(dirs) > 0 {
		logf("mcp-hub: %d local skill(s): %v", len(found.Order), found.Order)
	}
	return !same
}

// MARK: catalog

// rebuildCatalog rebuilds the catalog from the enabled servers' tools and
// tells initialized sessions what changed.
func (h *Hub) rebuildCatalog() {
	var sources []catalogSource
	for _, s := range h.serverList() {
		if info := s.Info(); info != nil && s.Enabled() {
			sources = append(sources, catalogSource{name: s.Name, entry: info, bare: s.Spec().Unprefixed})
		}
	}
	ls := h.localSkills()
	var local []map[string]any
	for _, n := range ls.Order {
		if h.localServed(ls.Skills[n]) {
			local = append(local, ls.Skills[n].entry())
		}
	}
	next := buildCatalog(sources, local, h.skillDisabled, h.opts.appName())
	h.addHistoryTools(next)
	h.mu.Lock()
	prev := h.cat
	h.cat = next
	close(h.catChanged)
	h.catChanged = make(chan struct{})
	h.mu.Unlock()
	toolsChanged := !sameJSON(prev.Tools, next.Tools)
	skillsChanged := !sameJSON(prev.Skills, next.Skills)
	if !sameJSON(prev.Resources, next.Resources) || !sameJSON(prev.ResourceTemplates, next.ResourceTemplates) {
		h.broadcast("notifications/resources/list_changed")
	}
	if !sameJSON(prev.Prompts, next.Prompts) {
		h.broadcast("notifications/prompts/list_changed")
	}
	if toolsChanged {
		h.broadcast("notifications/tools/list_changed")
	}
	if skillsChanged {
		msg := protocol.Notification("notifications/skills/list_changed", map[string]any{})
		for _, s := range h.sessions() {
			if s.initialized.Load() && s.skills.Load() {
				s.send(msg)
			}
		}
	}
	if toolsChanged || skillsChanged {
		h.changedSoon()
	}
}

// waitCatalog starts servers with no known tools and waits (up to timeout)
// until each has reported them or failed.
func (h *Hub) waitCatalog(timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	for _, s := range h.serverList() {
		s.prime()
	}
	for {
		ready := true
		for _, s := range h.serverList() {
			if !s.readyForCatalog() {
				ready = false
				break
			}
		}
		if ready || !time.Now().Before(deadline) {
			// A server marks itself ready a moment before it rebuilds the
			// catalog: don't answer from one that's missing it.
			if h.catalogStale() {
				h.rebuildCatalog()
			}
			return
		}
		h.mu.Lock()
		ch := h.catChanged
		h.mu.Unlock()
		select {
		case <-ch:
		case <-time.After(min(time.Until(deadline), 200*time.Millisecond)):
		}
	}
}

// cancel: a session cancelled one of its calls.
func (h *Hub) cancel(session int64, requestID, reason any) {
	for _, s := range h.allServers() {
		if s.cancel(session, requestID, reason) {
			return
		}
	}
}

// MARK: lifecycle

func (h *Hub) tick() {
	h.reloadConfig()
	if h.ticks.Add(1)%skillScanTicks == 0 && h.rescanSkills() {
		h.rebuildCatalog()
	}
	for _, s := range h.allServers() {
		s.idleCheck()
	}
	h.historyTick()
}

func (h *Hub) shutdown() {
	h.applyHTTP(config.HTTPConfig{})
	var wg sync.WaitGroup
	for _, s := range h.allServers() {
		wg.Add(1)
		go func() { defer wg.Done(); s.stop(h.opts.appName()+" is exiting", true) }()
	}
	wg.Wait()
	h.hist.mu.Lock()
	if h.hist.db != nil && !h.hist.running {
		h.hist.db.Close()
		h.hist.db = nil
	}
	h.hist.mu.Unlock()
}

// MARK: connections

func (h *Hub) serveConn(c *protocol.Conn) {
	defer c.Close()
	c.Raw().SetReadDeadline(time.Now().Add(10 * time.Second))
	line, err := c.ReadLine()
	if err != nil {
		return
	}
	c.Raw().SetReadDeadline(time.Time{})
	v, err := protocol.Decode(line)
	hello, _ := v.(map[string]any)
	if err != nil || hello["method"] != protocol.HelloMethod {
		c.Write(protocol.Error(nil, protocol.InvalidRequest, "say mcp-hub/hello first"))
		return
	}
	p := protocol.Params(hello)
	h.touch()
	switch p["channel"] {
	case protocol.ChannelMCP:
		ctx, _ := p["context"].(map[string]any)
		h.serveSession(c, ctx)
	case protocol.ChannelControl:
		h.serveControl(c)
	default:
		c.Write(protocol.Error(nil, protocol.InvalidRequest, fmt.Sprintf("unknown channel %v", p["channel"])))
	}
}

// newSession registers a session writing to out.
func (h *Hub) newSession(out sessionOut, ctx map[string]any) *Session {
	s := &Session{ID: h.nextSession.Add(1), Token: newSessionToken(), ConnectedAt: nowSecs(), out: out, context: ctx, upstream: map[string]upstream{}, listens: map[string]listenFilter{}}
	h.mu.Lock()
	h.sessionMap[s.ID] = s
	h.lastActive = time.Now()
	h.mu.Unlock()
	h.changedSoon()
	return s
}

// handleData serves one decoded message or batch from a session.
func (h *Hub) handleData(s *Session, v any) {
	switch t := v.(type) {
	case []any:
		for _, item := range t {
			if m, ok := item.(map[string]any); ok {
				h.handle(s, m)
			}
		}
	case map[string]any:
		h.handle(s, t)
	}
}

func (h *Hub) serveSession(c *protocol.Conn, ctx map[string]any) {
	s := h.newSession(c, ctx)
	for {
		line, err := c.ReadLine()
		if err != nil {
			break
		}
		v, err := protocol.Decode(line)
		if err != nil {
			s.send(protocol.Error(nil, protocol.ParseError, "parse error: "+err.Error()))
			continue
		}
		h.handleData(s, v)
	}
	h.endSession(s)
}

// endSession forgets a session: its calls, instances, subscriptions,
// tasks and parked questions.
func (h *Hub) endSession(s *Session) {
	h.mu.Lock()
	if h.sessionMap[s.ID] != s {
		h.mu.Unlock()
		return
	}
	delete(h.sessionMap, s.ID)
	h.lastActive = time.Now()
	h.mu.Unlock()
	for _, srv := range h.allServers() {
		srv.forgetSession(s.ID)
	}
	for _, srv := range h.serverList() {
		srv.dropSessionInstance(s.ID)
	}
	h.dropSubscriptions(s.ID)
	h.dropTasks(s.ID)
	h.dropParked(s.ID)
	s.close()
	info := s.info()
	logf("mcp-hub: session %d ended (cwd %s)", s.ID, info.Cwd)
	h.changedSoon()
}

// MARK: subscriptions

// changedSoon tells subscribers the hub's state changed, at most every
// 200 ms.
func (h *Hub) changedSoon() {
	h.subMu.Lock()
	defer h.subMu.Unlock()
	if len(h.subs) == 0 || h.dirty {
		return
	}
	h.dirty = true
	h.flushAt = time.AfterFunc(200*time.Millisecond, func() {
		h.subMu.Lock()
		h.dirty = false
		subs := make([]*protocol.Conn, 0, len(h.subs))
		for c := range h.subs {
			subs = append(subs, c)
		}
		h.subMu.Unlock()
		msg := protocol.Notification(protocol.NotifyChanged, map[string]any{})
		for _, c := range subs {
			c.Write(msg)
		}
	})
}

// MARK: reports

func (h *Hub) status() protocol.Status {
	servers := h.serversReport()
	st := protocol.Status{
		Running: true, Version: h.opts.Version, Protocol: protocol.Version, PID: os.Getpid(),
		StartedAt: h.startedAt, Socket: h.opts.Layout.Socket, Config: h.opts.Layout.ConfigFile,
		Log: h.opts.Layout.LogFile, Servers: len(servers.Servers), HTTP: h.httpStatus(), History: h.historyStatus(),
		Tools: len(h.catalog().Tools), Skills: len(h.catalog().Skills),
	}
	h.mu.Lock()
	st.Sessions = len(h.sessionMap)
	h.mu.Unlock()
	for _, s := range servers.Servers {
		if s.State == "running" {
			st.Up++
			st.MemoryKiB += s.MemoryKiB
		}
	}
	if h.opts.LaunchAgent != nil {
		st.LaunchAgent = h.opts.LaunchAgent()
	}
	return st
}

func (h *Hub) serversReport() protocol.ServersReport {
	list := h.serverList()
	states := make([]protocol.ServerState, len(list))
	var pids []int
	for i, s := range list {
		states[i] = s.snapshot()
		states[i].Instances = s.instanceStates()
		if states[i].PID > 0 {
			pids = append(pids, states[i].PID)
		}
		for _, in := range states[i].Instances {
			if in.PID > 0 {
				pids = append(pids, in.PID)
			}
		}
	}
	rss := proc.GroupRSSKiB(pids)
	for i := range states {
		states[i].MemoryKiB = rss[states[i].PID]
		running := 0
		for j := range states[i].Instances {
			in := &states[i].Instances[j]
			in.MemoryKiB = rss[in.PID]
			states[i].MemoryKiB += in.MemoryKiB
			states[i].Sessions += in.Sessions
			if in.State == "running" {
				running++
			}
		}
		// A server with running instances is running.
		if running > 0 && states[i].State != "disabled" {
			states[i].State = "running"
		}
	}
	cfg := h.config()
	// Keep the config file's order.
	order := map[string]int{}
	for i, s := range cfg.Servers {
		order[s.Name] = i
	}
	sort.SliceStable(states, func(a, b int) bool { return order[states[a].Name] < order[states[b].Name] })
	skipped := cfg.Skipped
	if skipped == nil {
		skipped = []protocol.Skipped{}
	}
	return protocol.ServersReport{HubRunning: true, Servers: states, Skipped: skipped, OfferXcodeTools: offerXcodeTools(states)}
}

func (h *Hub) sessionsReport() protocol.SessionsReport {
	out := protocol.SessionsReport{Sessions: []protocol.SessionInfo{}}
	for _, s := range h.sessions() {
		out.Sessions = append(out.Sessions, s.info())
	}
	return out
}

func (h *Hub) skillsReport() protocol.SkillsReport {
	cfg := h.config()
	rep := SkillsFromConfig(cfg, h.opts.Layout)
	rep.Installed = installedSkills(cfg, h.opts.Layout, h.skillsHome())
	rep.Store = config.Tilde(h.skillsHome().Store)
	rep.StoreKind = h.skillsHome().StoreKind()
	ls := h.localSkills()
	store := h.skillsHome().Store
	for _, n := range ls.Order {
		if ls.Skills[n].Root == store || h.appSkillDir(ls.Skills[n]) {
			continue // in Installed
		}
		rep.Skills = append(rep.Skills, markBuiltin(localSkillInfo(ls.Skills[n], !cfg.SkillDisabled(n)), cfg, ls.Skills[n].Root, h.opts.Layout.BaseDir()))
	}
	c := h.catalog()
	slugOf := map[string]string{}
	for slug, name := range c.Slugs {
		slugOf[name] = slug
	}
	for _, s := range h.serverList() {
		info := s.Info()
		if info == nil {
			continue
		}
		for _, raw := range info.Skills {
			e, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			name := skillName(e)
			id := ServerSkillID(s.Name, name)
			fm, _ := e["frontmatter"].(map[string]any)
			desc, _ := fm["description"].(string)
			uri, _ := e["uri"].(string)
			files := 0
			if r, ok := e["resources"].([]any); ok {
				files = len(r)
			}
			hubURI := uri
			if slug := slugOf[s.Name]; slug != "" {
				hubURI = toHub(slug, uri)
			}
			rep.Skills = append(rep.Skills, protocol.SkillInfo{
				URI: hubURI, Name: name, Description: desc, Source: "server", Server: s.Name,
				Files: files, Enabled: !cfg.SkillDisabled(id) && s.Enabled(), ID: id,
			})
		}
	}
	return rep
}

func localSkillInfo(s *LocalSkill, enabled bool) protocol.SkillInfo {
	desc, _ := s.Frontmatter["description"].(string)
	return protocol.SkillInfo{
		URI: s.uri("SKILL.md"), Name: s.Name, Description: desc, Source: "folder",
		Folder: config.Tilde(s.Root), Files: len(s.Files), Enabled: enabled, ID: s.Name,
	}
}

// markBuiltin marks a skill from a built-in skill folder.
func markBuiltin(i protocol.SkillInfo, cfg *config.Config, root, base string) protocol.SkillInfo {
	if cfg.IsBuiltinSkillFolder(root, base) {
		i.Builtin, i.Kind = true, "app"
	}
	return i
}

// SkillsFromConfig is the skills report without a running hub: the
// configured folders and the skills in them (servers' skills need the hub).
func SkillsFromConfig(cfg *config.Config, l config.Layout) protocol.SkillsReport {
	rep := protocol.SkillsReport{Folders: []protocol.SkillFolder{}, Skills: []protocol.SkillInfo{}, Installed: []protocol.InstalledSkill{}}
	for _, f := range cfg.AllSkillFolders() {
		dir := config.Expand(f, l.BaseDir())
		fi, err := os.Stat(dir)
		rep.Folders = append(rep.Folders, protocol.SkillFolder{Path: f, Exists: err == nil && fi.IsDir(), Skills: config.CountSkills(dir),
			Builtin: cfg.IsBuiltinSkillFolder(dir, l.BaseDir())})
	}
	return rep
}

// installedSkills lists the agents' installed skills, marking those the
// hub serves (its config lists their folder and they aren't turned off).
func installedSkills(cfg *config.Config, l config.Layout, home skills.Home) []protocol.InstalledSkill {
	sharedFolder := false
	for _, f := range cfg.SkillFolders {
		if config.Expand(f, l.BaseDir()) == home.Canonical {
			sharedFolder = true
		}
	}
	served := func(name string) bool { return cfg.SkillServed(name) && !cfg.SkillDisabled(name) }
	var folderServed func(string) bool
	if sharedFolder {
		folderServed = func(name string) bool { return !cfg.SkillDisabled(name) }
	}
	list, err := skills.List(home, served, folderServed)
	if err != nil {
		logf("mcp-hub: %v", err)
		return []protocol.InstalledSkill{}
	}
	return list
}

// LocalSkillsReport reads the configured folders directly, for when no hub
// runs.
func LocalSkillsReport(cfg *config.Config, l config.Layout, home skills.Home) protocol.SkillsReport {
	rep := SkillsFromConfig(cfg, l)
	rep.Installed = installedSkills(cfg, l, home)
	rep.Store = config.Tilde(home.Store)
	rep.StoreKind = home.StoreKind()
	var dirs []string
	for _, d := range cfg.AllSkillFolders() {
		dirs = append(dirs, config.Expand(d, l.BaseDir()))
	}
	prev := SetLogOutput(discard{})
	defer SetLogOutput(prev)
	ls := scanSkills(dirs)
	for _, n := range ls.Order {
		rep.Skills = append(rep.Skills, markBuiltin(localSkillInfo(ls.Skills[n], !cfg.SkillDisabled(n)), cfg, ls.Skills[n].Root, l.BaseDir()))
	}
	return rep
}

type discard struct{}

func (discard) Write(p []byte) (int, error) { return len(p), nil }

// MARK: control

func decodeParams[T any](p map[string]any) (T, error) {
	var out T
	b, err := json.Marshal(p)
	if err != nil {
		return out, err
	}
	err = json.Unmarshal(b, &out)
	return out, err
}

func (h *Hub) serveControl(c *protocol.Conn) {
	defer func() {
		h.subMu.Lock()
		delete(h.subs, c)
		h.subMu.Unlock()
	}()
	for {
		line, err := c.ReadLine()
		if err != nil {
			return
		}
		v, err := protocol.Decode(line)
		msg, _ := v.(map[string]any)
		if err != nil || msg == nil {
			c.Write(protocol.Error(nil, protocol.ParseError, "parse error"))
			continue
		}
		kind, method, id := protocol.Classify(msg)
		if kind != protocol.KindRequest {
			continue
		}
		params := protocol.Params(msg)
		go func() {
			result, err := h.control(c, method, params)
			if err != nil {
				code := protocol.InternalError
				var rpc *protocol.RPCError
				if errors.As(err, &rpc) {
					code = rpc.Code
				}
				c.Write(protocol.Error(id, code, errorText(err)))
				return
			}
			c.Write(protocol.Result(id, result))
		}()
	}
}

func errorText(err error) string {
	var rpc *protocol.RPCError
	if errors.As(err, &rpc) {
		return rpc.Message
	}
	return err.Error()
}

type nameParams struct {
	Name    string                `json:"name"`
	URI     string                `json:"uri"`
	Srv     string                `json:"serverName"`
	Names   []string              `json:"names"`
	All     bool                  `json:"all"`
	Refresh bool                  `json:"refresh"`
	Enabled *bool                 `json:"enabled"`
	Patch   protocol.ServerPatch  `json:"patch"`
	Server  protocol.ServerConfig `json:"server"`
	Path    string                `json:"path"`
	Skill   string                `json:"skill"`
}

// edited applies a config edit, reloads at once, and answers with its
// message.
func (h *Hub) edited(msg string, err error) (any, error) {
	if err != nil {
		return nil, err
	}
	h.reloadConfig()
	return protocol.Edited{Message: msg}, nil
}

func (h *Hub) control(c *protocol.Conn, method string, params map[string]any) (any, error) {
	path := h.opts.Layout.ConfigFile
	switch method {
	case protocol.MethodStatus:
		return h.status(), nil
	case protocol.MethodHistoryImport:
		if !h.historyOn() {
			return nil, errors.New("session history is off; turn it on first")
		}
		<-h.importHistory()
		return h.historyStatus(), nil
	case protocol.MethodServers:
		return h.serversReport(), nil
	case protocol.MethodSessions:
		return h.sessionsReport(), nil
	case protocol.MethodSkills:
		return h.skillsReport(), nil
	case protocol.MethodReload:
		h.mu.Lock()
		h.configRead = false
		h.skillsRead = false
		h.mu.Unlock()
		h.reloadConfig()
		h.rescanSkills()
		h.rebuildCatalog()
		return map[string]any{}, nil
	case protocol.MethodSubscribe:
		h.subMu.Lock()
		h.subs[c] = true
		h.subMu.Unlock()
		return map[string]any{}, nil
	case protocol.MethodImport:
		req, err := decodeParams[protocol.ImportRequest](params)
		if err != nil {
			return nil, &protocol.RPCError{Code: protocol.InvalidParams, Message: err.Error()}
		}
		plan, err := config.Import(config.ImportOptions{ImportRequest: req, ConfigFile: path, HubNames: h.opts.HubNames, AddCommand: h.opts.AddCommand, ServerName: h.opts.ServerName})
		if err != nil {
			return nil, err
		}
		if !req.DryRun {
			h.reloadConfig()
		}
		return plan, nil
	}
	p, err := decodeParams[nameParams](params)
	if err != nil {
		return nil, &protocol.RPCError{Code: protocol.InvalidParams, Message: err.Error()}
	}
	serverEdit := method == protocol.MethodServerAdd || method == protocol.MethodServerUpdate ||
		method == protocol.MethodServerRemove || method == protocol.MethodServerEnable
	if serverEdit && (h.isBuiltin(p.Name) || h.isBuiltin(p.Server.Name)) {
		return nil, &protocol.RPCError{Code: protocol.InvalidParams, Message: "that's a built-in server; it can't be changed or removed here"}
	}
	switch method {
	case protocol.MethodServerTools:
		return h.serverTools(p.Name, p.Refresh)
	case protocol.MethodSkillRead:
		return h.readSkill(p.URI, p.Srv, p.Name)
	case protocol.MethodServerRefresh:
		return h.refreshServers(p.Names, p.All)
	case protocol.MethodServerAdd:
		return h.edited(config.AddServer(path, p.Server))
	case protocol.MethodServerUpdate:
		return h.edited(config.UpdateServer(path, p.Name, p.Patch))
	case protocol.MethodServerRemove:
		return h.edited(config.RemoveServer(path, p.Name))
	case protocol.MethodServerEnable:
		if p.Enabled == nil {
			return nil, &protocol.RPCError{Code: protocol.InvalidParams, Message: "say enabled: true or false"}
		}
		return h.edited(config.SetServerEnabled(path, p.Name, *p.Enabled))
	case protocol.MethodServerRestart:
		s := h.server(p.Name)
		if s == nil {
			return nil, fmt.Errorf("there's no server named %s", p.Name)
		}
		s.restart()
		return protocol.Edited{Message: fmt.Sprintf("Stopped %s; the next call starts it again", p.Name)}, nil
	case protocol.MethodSkillFolderAdd:
		return h.edited(config.AddSkillFolder(path, p.Path))
	case protocol.MethodSkillFolderDel:
		if h.config().IsBuiltinSkillFolder(config.Expand(p.Path, h.opts.Layout.BaseDir()), h.opts.Layout.BaseDir()) {
			return nil, &protocol.RPCError{Code: protocol.InvalidParams, Message: "that's a built-in skill folder; turn its skills off instead"}
		}
		return h.edited(config.RemoveSkillFolder(path, p.Path))
	case protocol.MethodSkillServe:
		if p.Enabled == nil {
			return nil, &protocol.RPCError{Code: protocol.InvalidParams, Message: "say enabled: true or false"}
		}
		msg, err := config.SetSkillServed(path, p.Skill, *p.Enabled)
		if err != nil {
			return nil, err
		}
		h.reloadConfig()
		h.rebuildCatalog()
		return protocol.Edited{Message: msg}, nil
	case protocol.MethodSkillEnable:
		if p.Enabled == nil {
			return nil, &protocol.RPCError{Code: protocol.InvalidParams, Message: "say enabled: true or false"}
		}
		msg, err := config.SetSkillEnabled(path, p.Skill, *p.Enabled)
		if err != nil {
			return nil, err
		}
		h.reloadConfig()
		h.rebuildCatalog()
		return protocol.Edited{Message: msg}, nil
	}
	return nil, &protocol.RPCError{Code: protocol.MethodNotFound, Message: "unknown method " + method}
}

// OfflineServers is the servers report without a running hub: each
// configured server as stopped (or disabled), with its cached tool count.
func OfflineServers(cfg *config.Config, l config.Layout) protocol.ServersReport {
	rep := protocol.ServersReport{Servers: []protocol.ServerState{}, Skipped: cfg.Skipped}
	if rep.Skipped == nil {
		rep.Skipped = []protocol.Skipped{}
	}
	for _, s := range cfg.Servers {
		st := protocol.ServerState{Name: s.Name, Command: config.CommandLine(s), Enabled: s.Enabled, Mode: s.Mode, State: "stopped", IdleTimeoutSecs: s.IdleTimeoutSecs, Remote: s.URL != ""}
		if !s.Enabled {
			st.State = "disabled"
		}
		ls := launchOf(s)
		if e := loadValidCache(l.CacheDir, s.Name, fingerprint(s, ls.cwd, ls.pathEnv)); e != nil {
			n := len(e.Tools)
			st.Tools, st.Cached = &n, true
			if e.Skills != nil {
				k := len(e.Skills)
				st.Skills = &k
			}
		}
		rep.Servers = append(rep.Servers, st)
	}
	rep.OfferXcodeTools = offerXcodeTools(rep.Servers)
	return rep
}

// withBuiltins puts the embedding app's servers first, ahead of the config
// file's, and skips a configured server that takes a built-in's name.
func withBuiltins(cfg *config.Config, builtins []config.Server) *config.Config {
	if len(builtins) == 0 {
		return cfg
	}
	out := *cfg
	taken := map[string]bool{}
	out.Servers = make([]config.Server, 0, len(builtins)+len(cfg.Servers))
	for _, b := range builtins {
		b.Builtin = true
		if b.IdleTimeoutSecs <= 0 {
			b.IdleTimeoutSecs = config.DefaultIdleSecs
		}
		if b.Mode == "" {
			b.Mode = config.ModeShared
		}
		taken[b.Name] = true
		out.Servers = append(out.Servers, b)
	}
	out.Skipped = append([]protocol.Skipped(nil), cfg.Skipped...)
	for _, s := range cfg.Servers {
		if taken[s.Name] {
			out.Skipped = append(out.Skipped, protocol.Skipped{Name: s.Name, Reason: "the name is taken by a built-in server"})
			continue
		}
		out.Servers = append(out.Servers, s)
	}
	return &out
}

// isBuiltin reports whether name is one of the embedding app's servers.
func (h *Hub) isBuiltin(name string) bool {
	h.mu.Lock()
	builtins := h.builtinNow
	h.mu.Unlock()
	for _, b := range builtins {
		if b.Name == name {
			return true
		}
	}
	return false
}

// ReloadBuiltins evaluates Options.BuiltinsFunc again and applies the
// config with it: built-in servers it added or dropped start or stop, the
// tools catalog follows, and sessions stay connected.
func (h *Hub) ReloadBuiltins() {
	h.mu.Lock()
	h.configRead = false
	h.mu.Unlock()
	h.reloadConfig()
}

// catalogStale: an enabled server knows tools the catalog wasn't built
// from.
func (h *Hub) catalogStale() bool {
	c := h.catalog()
	for _, s := range h.serverList() {
		if info := s.Info(); info != nil && s.Enabled() && c.built[s.Name] != info {
			return true
		}
	}
	return false
}

func isDir(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}
