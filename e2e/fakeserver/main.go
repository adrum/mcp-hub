// A scripted stdio MCP server for the hub's end-to-end tests.
//
// Options: --name <serverInfo name>, --tools a,b,c (default
// echo,sleep,crash,progress,whoami,ask_roots), --instructions <text>,
// --spawn-log <path> (appends this process's pid on start).
//
// Tools: echo (replies arguments.text), sleep (waits arguments.ms, replies
// "slept <ms> <tag>"), crash (exits 3 without replying), progress (three
// progress notifications, then "done"), whoami (its pid), ask_roots (asks
// the client roots/list and replies with the answer), set_tools and
// set_skills (replace the list and send list_changed); anything else
// listed replies "called <name>".
//
// Skills (SEP-2640), declared only when a skills option is given: --skills
// a,b serves skills with SKILL.md, references/guide.md and assets/logo.png
// at <prefix><name>/... (--skill-prefix, default skill://);
// --dynamic-skills c serves skills with "resources": "dynamic";
// --skills-page N pages skills/list N at a time.
//
// --resources declares resources (with subscribe), prompts and
// completions: resource fake://<name>/readme, template
// fake://<name>/items/{id}, prompt greet (argument who). Tools
// add_resource (adds arguments.uri, sends list_changed) and touch (sends
// resources/updated for arguments.uri).
//
// --apps offers MCP Apps tools when the client declares the UI extension:
// show_widget (UI ui://<name>/widget) and refresh_<name> (app-only), and
// serves the widget's HTML.
//
// --tasks declares tasks for tool calls. A tools/call with a task answers
// with task-<n>; the tool runs as before (sleep honors ms) and the task
// completes with its result, sending notifications/tasks/status. Tool
// ask_task asks the requestor (elicitation/create) once tasks/result is
// waiting, and completes with the answer.
//
// --modern speaks only MCP 2026-07-28: it answers server/discover, refuses
// initialize and any request without the version in _meta, adds
// resultType to results, and sends list changes and resource updates only
// on a subscriptions/listen stream that asked for them, tagged with its
// id. Tool ask_mrtr answers input_required (an elicitation, requestState
// "st1") and, retried with the answer, "hello <name>".
// --exit-on-discover exits when asked server/discover (an older server
// that can't take it). Tool ask_elicit (any era) asks elicitation/create
// mid-call and replies with the answer.
package main

import (
	"bufio"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

type file struct {
	path, mime string
	body       []byte
}

type fake struct {
	name     string
	skillsOn bool
	extras   bool
	apps     bool
	tasksOn  bool
	modern   bool
	exitDisc bool
	// discoverDelay holds up the reply to server/discover (and so every
	// message after it, as a busy relay would) for this many ms.
	discoverDelay int
	listenID      any
	listenF       map[string]any
	claim         bool
	nextTask      int
	taskMap       map[string]*fakeTask
	uiOn          bool
	extraRes      []string
	subs          map[string]bool
	dynamic       []string
	prefix        string
	page          int

	mu      sync.Mutex
	out     *bufio.Writer
	tools   []string
	skills  []string
	asks    map[string]chan map[string]any
	nextAsk int
}

func (f *fake) send(m any) {
	b, _ := json.Marshal(m)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.out.Write(append(b, '\n'))
	f.out.Flush()
}

func (f *fake) reply(id any, text string) {
	f.send(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"content": []any{map[string]any{"type": "text", "text": text}}}})
}

func (f *fake) notFound(id any) {
	f.send(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": -32602, "message": "Resource not found"}})
}

type skillFiles struct {
	folder  string
	files   []file
	dynamic bool
}

func (f *fake) skillFiles() []skillFiles {
	f.mu.Lock()
	names := append([]string{}, f.skills...)
	f.mu.Unlock()
	var out []skillFiles
	add := func(skill string, dynamic bool) {
		md := fmt.Sprintf("---\nname: %s\ndescription: Fake skill %s from %s.\n---\n# %s\n\nSee [the guide](references/guide.md).\n", skill, skill, f.name, skill)
		out = append(out, skillFiles{f.prefix + skill, []file{
			{"SKILL.md", "text/markdown", []byte(md)},
			{"references/guide.md", "text/markdown", []byte(fmt.Sprintf("Guide for %s on %s\n", skill, f.name))},
			{"assets/logo.png", "image/png", []byte("\x89PNG\r\n\x1a\nfake")},
		}, dynamic})
	}
	for _, n := range names {
		add(n, false)
	}
	for _, n := range f.dynamic {
		add(n, true)
	}
	return out
}

func (f *fake) entries() []any {
	var out []any
	for _, s := range f.skillFiles() {
		skill := s.folder[strings.LastIndex(s.folder, "/")+1:]
		var resources any = "dynamic"
		if !s.dynamic {
			list := []any{}
			for _, fl := range s.files {
				sum := sha256.Sum256(fl.body)
				list = append(list, map[string]any{"uri": s.folder + "/" + fl.path, "digest": "sha256:" + hex.EncodeToString(sum[:]), "size": len(fl.body)})
			}
			resources = list
		}
		out = append(out, map[string]any{
			"uri":         s.folder + "/SKILL.md",
			"frontmatter": map[string]any{"name": skill, "description": fmt.Sprintf("Fake skill %s from %s.", skill, f.name)},
			"resources":   resources,
		})
	}
	return out
}

func (f *fake) file(uri string) (string, []byte, bool) {
	for _, s := range f.skillFiles() {
		for _, fl := range s.files {
			if s.folder+"/"+fl.path == uri {
				return fl.mime, fl.body, true
			}
		}
	}
	return "", nil, false
}

func (f *fake) children(uri string) []any {
	for _, s := range f.skillFiles() {
		rel := ""
		if uri != s.folder {
			r, ok := strings.CutPrefix(uri, s.folder+"/")
			if !ok {
				continue
			}
			rel = r
		}
		prefix := ""
		if rel != "" {
			prefix = rel + "/"
		}
		var kids []any
		seen := map[string]bool{}
		for _, fl := range s.files {
			rest, ok := strings.CutPrefix(fl.path, prefix)
			if !ok {
				continue
			}
			child, dir := rest, false
			if i := strings.Index(rest, "/"); i >= 0 {
				child, dir = rest[:i], true
			}
			if seen[child] {
				continue
			}
			seen[child] = true
			mime := fl.mime
			if dir {
				mime = "inode/directory"
			}
			kids = append(kids, map[string]any{"uri": s.folder + "/" + prefix + child, "name": child, "mimeType": mime})
		}
		return kids
	}
	return nil
}

func (f *fake) toolDefs() []any {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []any
	for _, t := range f.tools {
		def := map[string]any{"name": t, "description": "fake tool " + t, "inputSchema": map[string]any{"type": "object"}}
		if f.tasksOn || f.claim {
			def["execution"] = map[string]any{"taskSupport": "optional"}
		}
		out = append(out, def)
	}
	return out
}

func list(s string) []string {
	var out []string
	for _, x := range strings.Split(s, ",") {
		if x != "" {
			out = append(out, x)
		}
	}
	return out
}

func main() {
	name := flag.String("name", "fake", "")
	tools := flag.String("tools", "echo,sleep,crash,progress,whoami,ask_roots", "")
	instructions := flag.String("instructions", "", "")
	skills := flag.String("skills", "\x00", "")
	dynamic := flag.String("dynamic-skills", "\x00", "")
	prefix := flag.String("skill-prefix", "skill://", "")
	page := flag.Int("skills-page", 0, "")
	extras := flag.Bool("resources", false, "")
	apps := flag.Bool("apps", false, "")
	tasks := flag.Bool("tasks", false, "")
	modern := flag.Bool("modern", false, "")
	exitDisc := flag.Bool("exit-on-discover", false, "")
	discoverDelay := flag.Int("discover-delay", 0, "")
	claim := flag.Bool("claim-task-support", false, "")
	spawnLog := flag.String("spawn-log", "", "")
	flag.Parse()
	if *spawnLog != "" {
		if fl, err := os.OpenFile(*spawnLog, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
			fmt.Fprintln(fl, os.Getpid())
			fl.Close()
		}
	}
	fmt.Fprintf(os.Stderr, "fake server %s up\n", *name)
	f := &fake{name: *name, prefix: *prefix, page: *page, out: bufio.NewWriter(os.Stdout), tools: list(*tools), asks: map[string]chan map[string]any{}}
	f.extras, f.subs, f.apps = *extras, map[string]bool{}, *apps
	f.tasksOn, f.taskMap, f.claim = *tasks, map[string]*fakeTask{}, *claim
	f.modern, f.exitDisc, f.discoverDelay = *modern, *exitDisc, *discoverDelay
	if f.extras {
		f.extraRes = []string{"fake://" + *name + "/readme"}
	}
	if *skills != "\x00" {
		f.skillsOn, f.skills = true, list(*skills)
	}
	if *dynamic != "\x00" {
		f.skillsOn, f.dynamic = true, list(*dynamic)
	}
	r := bufio.NewReaderSize(os.Stdin, 1<<20)
	for {
		line, err := r.ReadBytes('\n')
		if len(strings.TrimSpace(string(line))) > 0 {
			var msg map[string]any
			if json.Unmarshal(line, &msg) == nil {
				f.handle(msg, *instructions)
			}
		}
		if err != nil {
			return
		}
	}
}

func (f *fake) handle(msg map[string]any, instructions string) {
	method, _ := msg["method"].(string)
	id, hasID := msg["id"]
	params, _ := msg["params"].(map[string]any)
	if !hasID {
		return
	}
	result := func(r any) { f.send(map[string]any{"jsonrpc": "2.0", "id": id, "result": r}) }
	uri, _ := params["uri"].(string)
	if method == "server/discover" && f.exitDisc {
		os.Exit(4)
	}
	if f.modern && method != "" {
		if f.handleModern(id, method, params, instructions) {
			return
		}
		result = func(r any) {
			if m, ok := r.(map[string]any); ok {
				m["resultType"] = "complete"
			}
			f.send(map[string]any{"jsonrpc": "2.0", "id": id, "result": r})
		}
	}
	switch {
	case method == "initialize":
		cc, _ := params["capabilities"].(map[string]any)
		ext, _ := cc["extensions"].(map[string]any)
		if ui, ok := ext["io.modelcontextprotocol/ui"].(map[string]any); ok && f.apps {
			types, _ := ui["mimeTypes"].([]any)
			f.uiOn = len(types) > 0 && types[0] == "text/html;profile=mcp-app"
		}
		caps := map[string]any{"tools": map[string]any{"listChanged": true}}
		if f.tasksOn {
			caps["tasks"] = map[string]any{"list": map[string]any{}, "cancel": map[string]any{},
				"requests": map[string]any{"tools": map[string]any{"call": map[string]any{}}}}
		}
		if f.extras {
			caps["resources"] = map[string]any{"subscribe": true, "listChanged": true}
			caps["prompts"] = map[string]any{"listChanged": true}
			caps["completions"] = map[string]any{}
		}
		if f.skillsOn {
			caps["extensions"] = map[string]any{"io.modelcontextprotocol/skills": map[string]any{"directoryRead": true}}
		}
		r := map[string]any{"protocolVersion": "2025-06-18", "capabilities": caps, "serverInfo": map[string]any{"name": f.name, "version": "1.0.0"}}
		if instructions != "" {
			r["instructions"] = instructions
		}
		result(r)
	case method == "tools/list":
		defs := f.toolDefs()
		if f.uiOn {
			defs = append(defs,
				map[string]any{"name": "show_widget", "description": "shows a widget", "inputSchema": map[string]any{"type": "object"},
					"_meta": map[string]any{"ui": map[string]any{"resourceUri": "ui://" + f.name + "/widget"}}},
				map[string]any{"name": "refresh_" + f.name, "description": "app-only refresh", "inputSchema": map[string]any{"type": "object"},
					"_meta": map[string]any{"ui": map[string]any{"resourceUri": "ui://" + f.name + "/widget", "visibility": []any{"app"}}}})
		}
		result(map[string]any{"tools": defs})
	case method == "resources/read" && f.uiOn && strings.HasPrefix(uri, "ui://"):
		result(map[string]any{"contents": []any{map[string]any{"uri": uri, "mimeType": "text/html;profile=mcp-app", "text": "<html>widget of " + f.name + "</html>"}}})
	case method == "ping":
		result(map[string]any{})
	case method == "skills/list" && f.skillsOn:
		all := f.entries()
		start := 0
		if c, ok := params["cursor"].(string); ok {
			start, _ = strconv.Atoi(c)
		}
		size := f.page
		if size == 0 {
			size = max(len(all), 1)
		}
		end := min(start+size, len(all))
		r := map[string]any{"skills": []any{}}
		if start < len(all) {
			r["skills"] = all[start:end]
		}
		if start+size < len(all) {
			r["nextCursor"] = strconv.Itoa(start + size)
		}
		result(r)
	case f.extras && method == "resources/list":
		f.mu.Lock()
		var res []any
		for _, u := range f.extraRes {
			res = append(res, map[string]any{"uri": u, "name": u[strings.LastIndex(u, "/")+1:], "mimeType": "text/plain"})
		}
		f.mu.Unlock()
		result(map[string]any{"resources": res})
	case f.extras && method == "resources/templates/list":
		result(map[string]any{"resourceTemplates": []any{map[string]any{"uriTemplate": "fake://" + f.name + "/items/{id}", "name": "item"}}})
	case f.extras && method == "resources/read" && strings.HasPrefix(uri, "fake://"):
		result(map[string]any{"contents": []any{map[string]any{"uri": uri, "mimeType": "text/plain", "text": "contents of " + uri + " from " + f.name}}})
	case f.extras && (method == "resources/subscribe" || method == "resources/unsubscribe"):
		f.mu.Lock()
		f.subs[uri] = method == "resources/subscribe"
		f.mu.Unlock()
		fmt.Fprintf(os.Stderr, "%s %s\n", method, uri)
		result(map[string]any{})
	case f.extras && method == "prompts/list":
		result(map[string]any{"prompts": []any{map[string]any{"name": "greet", "description": "Greets someone", "arguments": []any{map[string]any{"name": "who", "required": true}}}}})
	case f.extras && method == "prompts/get":
		name, _ := params["name"].(string)
		if name != "greet" {
			f.send(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": -32602, "message": "unknown prompt " + name}})
			return
		}
		args, _ := params["arguments"].(map[string]any)
		who, _ := args["who"].(string)
		result(map[string]any{"messages": []any{map[string]any{"role": "user", "content": map[string]any{"type": "text", "text": "Hello " + who + " from " + f.name}}}})
	case f.extras && method == "completion/complete":
		ref, _ := params["ref"].(map[string]any)
		arg, _ := params["argument"].(map[string]any)
		prefix, _ := arg["value"].(string)
		values := []any{}
		for _, v := range []string{"alpha", "beta", "bravo"} {
			if strings.HasPrefix(v, prefix) {
				values = append(values, fmt.Sprintf("%v:%s", ref["name"], v))
			}
		}
		if ref["type"] == "ref/resource" {
			values = append(values, fmt.Sprintf("%v", ref["uri"]))
		}
		result(map[string]any{"completion": map[string]any{"values": values, "hasMore": false}})
	case method == "resources/read" && f.skillsOn:
		mime, body, ok := f.file(uri)
		if !ok {
			f.notFound(id)
			return
		}
		c := map[string]any{"uri": uri, "mimeType": mime}
		if strings.HasPrefix(mime, "text/") {
			c["text"] = string(body)
		} else {
			c["blob"] = base64.StdEncoding.EncodeToString(body)
		}
		result(map[string]any{"contents": []any{c}})
	case method == "resources/directory/read" && f.skillsOn:
		kids := f.children(strings.TrimRight(uri, "/"))
		if len(kids) == 0 {
			f.notFound(id)
			return
		}
		result(map[string]any{"resources": kids})
	case method == "tools/call" && f.tasksOn && params["task"] != nil:
		result(map[string]any{"task": f.startTask(params)})
	case f.tasksOn && method == "tasks/get":
		tid, _ := params["taskId"].(string)
		if t := f.task(tid); t != nil {
			result(t.state())
		} else {
			f.send(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": -32602, "message": "no such task"}})
		}
	case f.tasksOn && method == "tasks/list":
		f.mu.Lock()
		var all []any
		for _, t := range f.taskMap {
			all = append(all, t.state())
		}
		f.mu.Unlock()
		result(map[string]any{"tasks": all})
	case f.tasksOn && method == "tasks/cancel":
		tid, _ := params["taskId"].(string)
		if t := f.task(tid); t != nil {
			t.finish("cancelled", nil)
			result(t.state())
		} else {
			f.send(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": -32602, "message": "no such task"}})
		}
	case f.tasksOn && method == "tasks/result":
		tid, _ := params["taskId"].(string)
		t := f.task(tid)
		if t == nil {
			f.send(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": -32602, "message": "no such task"}})
			return
		}
		go func() {
			close(t.waiting)
			<-t.done
			r := map[string]any{"content": []any{map[string]any{"type": "text", "text": t.text}},
				"_meta": map[string]any{"io.modelcontextprotocol/related-task": map[string]any{"taskId": t.id}}}
			if t.status != "completed" {
				r["isError"] = true
			}
			f.send(map[string]any{"jsonrpc": "2.0", "id": id, "result": r})
		}()
	case method == "tools/call":
		go f.call(id, params)
	case method != "":
		f.send(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": -32601, "message": "method not found"}})
	default:
		// A reply to one of our requests.
		key := fmt.Sprint(id)
		f.mu.Lock()
		ch := f.asks[key]
		delete(f.asks, key)
		f.mu.Unlock()
		if ch != nil {
			ch <- msg
		}
	}
}

type fakeTask struct {
	f       *fake
	id      string
	mu      sync.Mutex
	status  string
	text    string
	waiting chan struct{}
	done    chan struct{}
}

func (t *fakeTask) state() map[string]any {
	t.mu.Lock()
	defer t.mu.Unlock()
	return map[string]any{"taskId": t.id, "status": t.status, "createdAt": "2026-01-01T00:00:00Z", "lastUpdatedAt": "2026-01-01T00:00:00Z", "ttl": 60000, "pollInterval": 50}
}

func (t *fakeTask) finish(status string, text *string) {
	t.mu.Lock()
	if t.status != "working" && t.status != "input_required" {
		t.mu.Unlock()
		return
	}
	t.status = status
	if text != nil {
		t.text = *text
	}
	t.mu.Unlock()
	close(t.done)
	t.f.send(map[string]any{"jsonrpc": "2.0", "method": "notifications/tasks/status", "params": t.state()})
}

func (f *fake) task(id string) *fakeTask {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.taskMap[id]
}

func (f *fake) startTask(params map[string]any) map[string]any {
	f.mu.Lock()
	f.nextTask++
	t := &fakeTask{f: f, id: fmt.Sprintf("task-%d", f.nextTask), status: "working", waiting: make(chan struct{}), done: make(chan struct{})}
	f.taskMap[t.id] = t
	f.mu.Unlock()
	tool, _ := params["name"].(string)
	args, _ := params["arguments"].(map[string]any)
	go func() {
		switch tool {
		case "ask_task":
			<-t.waiting
			t.mu.Lock()
			t.status = "input_required"
			t.mu.Unlock()
			f.mu.Lock()
			f.nextAsk++
			askID := fmt.Sprintf("ask-%d", f.nextAsk)
			ch := make(chan map[string]any, 1)
			f.asks[askID] = ch
			f.mu.Unlock()
			f.send(map[string]any{"jsonrpc": "2.0", "id": askID, "method": "elicitation/create", "params": map[string]any{
				"message": "name?", "requestedSchema": map[string]any{"type": "object"},
				"_meta": map[string]any{"io.modelcontextprotocol/related-task": map[string]any{"taskId": t.id}}}})
			answer := <-ch
			b, _ := json.Marshal(answer["result"])
			text := "answered " + string(b)
			t.mu.Lock()
			t.status = "working"
			t.mu.Unlock()
			t.finish("completed", &text)
		default:
			ms := 50.0
			if n, ok := args["ms"].(float64); ok {
				ms = n
			}
			time.Sleep(time.Duration(ms) * time.Millisecond)
			text := fmt.Sprintf("task %s ran %s", t.id, tool)
			t.finish("completed", &text)
		}
	}()
	return t.state()
}

// notify sends a notification; a modern server sends it only on a listen
// stream that asked for it (flag, or uri among its resources), tagged.
func (f *fake) notify(method string, params map[string]any, flag, uri string) {
	if !f.modern {
		f.send(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
		return
	}
	f.mu.Lock()
	filter, sub := f.listenF, f.listenID
	f.mu.Unlock()
	if filter == nil {
		return
	}
	wanted := flag != "" && filter[flag] == true
	if uri != "" {
		l, _ := filter["resourceSubscriptions"].([]any)
		for _, x := range l {
			if x == uri {
				wanted = true
			}
		}
	}
	if !wanted {
		return
	}
	p := map[string]any{"_meta": map[string]any{"io.modelcontextprotocol/subscriptionId": sub}}
	for k, v := range params {
		p[k] = v
	}
	f.send(map[string]any{"jsonrpc": "2.0", "method": method, "params": p})
}

// handleModern answers what's different in 2026-07-28; false lets the
// usual handling go on.
func (f *fake) handleModern(id any, method string, params map[string]any, instructions string) bool {
	fail := func(code int, msg string) {
		f.send(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": code, "message": msg}})
	}
	meta, _ := params["_meta"].(map[string]any)
	if meta["io.modelcontextprotocol/protocolVersion"] != "2026-07-28" {
		fail(-32602, "missing io.modelcontextprotocol/protocolVersion in _meta")
		return true
	}
	switch method {
	case "initialize":
		fail(-32601, "method not found")
	case "server/discover":
		time.Sleep(time.Duration(f.discoverDelay) * time.Millisecond)
		caps := map[string]any{"tools": map[string]any{"listChanged": true}, "resources": map[string]any{"listChanged": true}}
		f.send(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{
			"resultType": "complete", "supportedVersions": []any{"2026-07-28"}, "capabilities": caps,
			"instructions": instructions, "ttlMs": 0, "cacheScope": "private",
			"_meta": map[string]any{"io.modelcontextprotocol/serverInfo": map[string]any{"name": f.name, "version": "2.0.0"}}}})
	case "subscriptions/listen":
		filter, _ := params["notifications"].(map[string]any)
		f.mu.Lock()
		f.listenID, f.listenF = id, filter
		f.mu.Unlock()
		fmt.Fprintf(os.Stderr, "listen %v\n", filter["resourceSubscriptions"])
		f.send(map[string]any{"jsonrpc": "2.0", "method": "notifications/subscriptions/acknowledged",
			"params": map[string]any{"_meta": map[string]any{"io.modelcontextprotocol/subscriptionId": id}, "notifications": filter}})
	case "tools/call":
		if params["name"] != "ask_mrtr" {
			return false
		}
		answers, _ := params["inputResponses"].(map[string]any)
		if answers == nil || params["requestState"] != "st1" {
			f.send(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"resultType": "input_required",
				"inputRequests": map[string]any{"q": map[string]any{"method": "elicitation/create", "params": map[string]any{"message": "name?", "requestedSchema": map[string]any{"type": "object"}}}},
				"requestState":  "st1"}})
			return true
		}
		name, _ := dig(answers, "q", "content", "name").(string)
		f.send(map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{"resultType": "complete", "content": []any{map[string]any{"type": "text", "text": "hello " + name}}}})
	default:
		return false
	}
	return true
}

func dig(v any, path ...string) any {
	for _, p := range path {
		m, _ := v.(map[string]any)
		v = m[p]
	}
	return v
}

func (f *fake) call(id any, params map[string]any) {
	tool, _ := params["name"].(string)
	args, _ := params["arguments"].(map[string]any)
	switch tool {
	case "echo":
		s, _ := args["text"].(string)
		f.reply(id, s)
	case "sleep":
		ms := 100.0
		if n, ok := args["ms"].(float64); ok {
			ms = n
		}
		time.Sleep(time.Duration(ms) * time.Millisecond)
		tag, _ := args["tag"].(string)
		f.reply(id, fmt.Sprintf("slept %d %s", int(ms), tag))
	case "crash":
		f.mu.Lock()
		f.out.Flush()
		os.Exit(3)
	case "progress":
		if meta, ok := params["_meta"].(map[string]any); ok && meta["progressToken"] != nil {
			for i := 1; i <= 3; i++ {
				f.send(map[string]any{"jsonrpc": "2.0", "method": "notifications/progress", "params": map[string]any{"progressToken": meta["progressToken"], "progress": i, "total": 3}})
				time.Sleep(20 * time.Millisecond)
			}
		}
		f.reply(id, "done")
	case "add_resource":
		u, _ := args["uri"].(string)
		f.mu.Lock()
		f.extraRes = append(f.extraRes, u)
		f.mu.Unlock()
		f.notify("notifications/resources/list_changed", map[string]any{}, "resourcesListChanged", "")
		f.reply(id, "ok")
	case "touch":
		u, _ := args["uri"].(string)
		f.notify("notifications/resources/updated", map[string]any{"uri": u}, "", u)
		f.reply(id, "ok")
	case "meta":
		b, _ := json.Marshal(params["_meta"])
		f.reply(id, string(b))
	case "whoami":
		f.reply(id, strconv.Itoa(os.Getpid()))
	case "ask_roots":
		f.mu.Lock()
		f.nextAsk++
		askID := fmt.Sprintf("ask-%d", f.nextAsk)
		ch := make(chan map[string]any, 1)
		f.asks[askID] = ch
		f.mu.Unlock()
		f.send(map[string]any{"jsonrpc": "2.0", "id": askID, "method": "roots/list", "params": map[string]any{}})
		select {
		case answer := <-ch:
			b, _ := json.Marshal(answer)
			f.reply(id, string(b))
		case <-time.After(10 * time.Second):
			f.reply(id, "no answer")
		}
	case "ask_elicit":
		f.mu.Lock()
		f.nextAsk++
		askID := fmt.Sprintf("ask-%d", f.nextAsk)
		ch := make(chan map[string]any, 1)
		f.asks[askID] = ch
		f.mu.Unlock()
		f.send(map[string]any{"jsonrpc": "2.0", "id": askID, "method": "elicitation/create", "params": map[string]any{"message": "name?", "requestedSchema": map[string]any{"type": "object"}}})
		select {
		case answer := <-ch:
			b, _ := json.Marshal(answer["result"])
			f.reply(id, "answered "+string(b))
		case <-time.After(10 * time.Second):
			f.reply(id, "no answer")
		}
	case "set_tools", "set_skills":
		var names []string
		key := "tools"
		if tool == "set_skills" {
			key = "skills"
		}
		if a, ok := args[key].([]any); ok {
			for _, x := range a {
				if s, ok := x.(string); ok {
					names = append(names, s)
				}
			}
		}
		f.mu.Lock()
		if tool == "set_tools" {
			f.tools = names
		} else {
			f.skills = names
		}
		f.mu.Unlock()
		f.notify("notifications/"+key+"/list_changed", map[string]any{}, "toolsListChanged", "")
		f.reply(id, "ok")
	default:
		f.reply(id, "called "+tool)
	}
}
