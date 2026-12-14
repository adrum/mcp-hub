//go:build !windows

package e2e

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const ext = "io.modelcontextprotocol/skills"

func result(t *testing.T, r map[string]any) map[string]any {
	t.Helper()
	if r["error"] != nil {
		t.Fatalf("unexpected error: %v", r)
	}
	return r["result"].(map[string]any)
}

func errorCode(t *testing.T, r map[string]any) int {
	t.Helper()
	c := num(dig(r, "error", "code"))
	if c == -1 {
		t.Fatalf("expected an error: %v", r)
	}
	return c
}

func uris(list any) []string {
	var out []string
	for _, e := range list.([]any) {
		out = append(out, e.(map[string]any)["uri"].(string))
	}
	return out
}

func names(list any) []string {
	var out []string
	for _, e := range list.([]any) {
		out = append(out, e.(map[string]any)["name"].(string))
	}
	return out
}

func find(t *testing.T, list any, uri string) map[string]any {
	t.Helper()
	for _, e := range list.([]any) {
		if m := e.(map[string]any); m["uri"] == uri {
			return m
		}
	}
	t.Fatalf("%s not in %v", uri, list)
	return nil
}

func sha(b []byte) string {
	s := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(s[:])
}

func digestOf(t *testing.T, entry map[string]any, uri string) (string, int) {
	r := find(t, entry["resources"], uri)
	return r["digest"].(string), num(r["size"])
}

func bytesOf(c map[string]any) []byte {
	if s, ok := c["text"].(string); ok {
		return []byte(s)
	}
	b, _ := base64.StdEncoding.DecodeString(c["blob"].(string))
	return b
}

func allSkills(t *testing.T, s *shim) []any {
	t.Helper()
	res := result(t, s.request("skills/list", map[string]any{}))
	if res["resultType"] != "complete" || num(res["ttlMs"]) != 60000 || res["cacheScope"] != "private" || res["nextCursor"] != nil {
		t.Fatalf("hints: %v", res)
	}
	return res["skills"].([]any)
}

// A server's skills are listed under its own prefix, and gets, reads and
// directory reads map back to the server's URIs and out again intact.
func TestServerSkillsAreNamespacedAndRoundTrip(t *testing.T) {
	e := newEnv(t)
	e.writeConfig(
		e.fake("acme", []string{"echo", "set_skills"}, "--skills", "acme-docs,guide-two", "--dynamic-skills", "live"),
		e.fake("gh", []string{"echo"}, "--skills", "review", "--skill-prefix", "github://repo/"),
	)
	e.startDaemon()
	s := e.shim()
	init := s.initialize()
	if dig(init, "result", "capabilities", "extensions", ext, "directoryRead") != true {
		t.Fatal(init)
	}
	list := allSkills(t, s)
	docsURI := "skill://acme.connector/acme-docs/SKILL.md"
	listed := uris(list)
	for _, u := range []string{docsURI, "skill://acme.connector/guide-two/SKILL.md", "skill://acme.connector/live/SKILL.md", "skill://gh.connector/~github/repo/review/SKILL.md"} {
		if !slices.Contains(listed, u) {
			t.Fatalf("%s missing from %v", u, listed)
		}
	}
	docs := find(t, list, docsURI)
	for _, u := range uris(docs["resources"]) {
		if !strings.HasPrefix(u, "skill://acme.connector/acme-docs/") {
			t.Fatal(u)
		}
	}
	meta := dig(docs, "_meta", "io.mcp-hub/server").(map[string]any)
	if meta["name"] != "acme" || meta["slug"] != "acme" || meta["uri"] != "skill://acme-docs/SKILL.md" {
		t.Fatal(meta)
	}
	if find(t, list, "skill://acme.connector/live/SKILL.md")["resources"] != "dynamic" {
		t.Fatal("live isn't dynamic")
	}
	got := result(t, s.request("skills/get", map[string]any{"uri": docsURI}))
	if got["resultType"] != "complete" || fmt.Sprint(got["skill"]) != fmt.Sprint(docs) {
		t.Fatalf("get: %v", got)
	}

	// Reads pass the bytes through: they match the listed digests.
	for _, file := range []string{"SKILL.md", "references/guide.md", "assets/logo.png"} {
		uri := "skill://acme.connector/acme-docs/" + file
		c := dig(result(t, s.request("resources/read", map[string]any{"uri": uri})), "contents", 0).(map[string]any)
		if c["uri"] != uri {
			t.Fatal(c)
		}
		b := bytesOf(c)
		d, size := digestOf(t, docs, uri)
		if d != sha(b) || size != len(b) {
			t.Fatalf("%s: digest or size mismatch", uri)
		}
		if strings.HasSuffix(file, ".png") {
			if c["blob"] == nil {
				t.Fatal(c)
			}
		} else if !strings.Contains(c["text"].(string), "acme") {
			t.Fatal(c)
		}
	}

	// Directory reads of a listed skill come from its file list.
	root := result(t, s.request("resources/directory/read", map[string]any{"uri": "skill://acme.connector/acme-docs"}))
	if !slices.Equal(names(root["resources"]), []string{"SKILL.md", "assets", "references"}) ||
		dig(root, "resources", 1, "mimeType") != "inode/directory" ||
		dig(root, "resources", 1, "uri") != "skill://acme.connector/acme-docs/assets" {
		t.Fatal(root)
	}
	refs := result(t, s.request("resources/directory/read", map[string]any{"uri": "skill://acme.connector/acme-docs/references/"}))
	if !slices.Equal(uris(refs["resources"]), []string{"skill://acme.connector/acme-docs/references/guide.md"}) {
		t.Fatal(refs)
	}

	// A dynamic skill's files and folders are asked of the server.
	r := result(t, s.request("resources/read", map[string]any{"uri": "skill://acme.connector/live/references/guide.md"}))
	if dig(r, "contents", 0, "text") != "Guide for live on acme\n" {
		t.Fatal(r)
	}
	d := result(t, s.request("resources/directory/read", map[string]any{"uri": "skill://acme.connector/live"}))
	if !slices.Equal(uris(d["resources"]), []string{"skill://acme.connector/live/SKILL.md", "skill://acme.connector/live/references", "skill://acme.connector/live/assets"}) {
		t.Fatal(d)
	}

	// Another scheme rides as ~scheme and comes back the same.
	review := "skill://gh.connector/~github/repo/review/SKILL.md"
	c := dig(result(t, s.request("resources/read", map[string]any{"uri": review})), "contents", 0).(map[string]any)
	if c["uri"] != review || !strings.Contains(c["text"].(string), "name: review") {
		t.Fatal(c)
	}

	// Unknown skills, files and folders, and climbing out, are -32602.
	missing := s.request("resources/read", map[string]any{"uri": "skill://acme.connector/acme-docs/missing.md"})
	if errorCode(t, missing) != -32602 || dig(missing, "error", "message") != "Resource [skill://acme.connector/acme-docs/missing.md] not found." {
		t.Fatal(missing)
	}
	nope := s.request("skills/get", map[string]any{"uri": "skill://acme.connector/nope/SKILL.md"})
	if errorCode(t, nope) != -32602 || dig(nope, "error", "message") != "No skill is served at skill://acme.connector/nope/SKILL.md" {
		t.Fatal(nope)
	}
	fileDir := s.request("resources/directory/read", map[string]any{"uri": docsURI})
	if errorCode(t, fileDir) != -32602 || !strings.HasSuffix(dig(fileDir, "error", "message").(string), "is not a directory resource") {
		t.Fatal(fileDir)
	}
	for _, bad := range []string{"skill://acme.connector/acme-docs/../guide-two/SKILL.md", "skill://other.connector/acme-docs/SKILL.md", "skill://acme.connector/~file/etc/passwd"} {
		if errorCode(t, s.request("resources/read", map[string]any{"uri": bad})) != -32602 {
			t.Fatal(bad)
		}
	}

	// A server announcing new skills refreshes the list.
	s.clearSeen()
	if got := text(t, s.call("acme_set_skills", map[string]any{"skills": []string{"acme-docs", "fresh"}})); got != "ok" {
		t.Fatal(got)
	}
	if s.take(isMethod("notifications/skills/list_changed"), timeout) == nil {
		t.Fatal("no skills list_changed")
	}
	list = allSkills(t, s)
	if !slices.Contains(uris(list), "skill://acme.connector/fresh/SKILL.md") || slices.Contains(uris(list), "skill://acme.connector/guide-two/SKILL.md") {
		t.Fatal(uris(list))
	}
	b, _ := os.ReadFile(e.cacheFile("acme"))
	if !strings.Contains(string(b), "skill://fresh/SKILL.md") {
		t.Fatal("cache not refreshed")
	}
}

// skills/list and skills/get come from the cache without starting the
// server; reading a file starts it.
func TestCachedSkillsListDoesNotSpawn(t *testing.T) {
	e := newEnv(t)
	e.writeConfig(e.fake("acme", []string{"echo"}, "--skills", "acme-docs"))
	e.startDaemon()
	{
		s := e.shim()
		s.initialize()
		if len(allSkills(t, s)) != 1 {
			t.Fatal("want one skill")
		}
		s.close()
	}
	if len(e.spawns("acme")) != 1 {
		t.Fatal("spawns")
	}
	e.stopDaemon()

	e.startDaemon()
	s := e.shim()
	init := s.initialize()
	if dig(init, "result", "capabilities", "extensions", ext) == nil {
		t.Fatal(init)
	}
	uri := "skill://acme.connector/acme-docs/SKILL.md"
	if !slices.Equal(uris(allSkills(t, s)), []string{uri}) {
		t.Fatal("list")
	}
	if result(t, s.request("skills/get", map[string]any{"uri": uri}))["skill"] == nil {
		t.Fatal("get")
	}
	d := result(t, s.request("resources/directory/read", map[string]any{"uri": "skill://acme.connector/acme-docs"}))
	if !slices.Equal(names(d["resources"]), []string{"SKILL.md", "assets", "references"}) {
		t.Fatal(d)
	}
	if len(e.spawns("acme")) != 1 {
		t.Fatal("listing started the server")
	}
	if st := e.serverState("acme"); st["state"] != "stopped" {
		t.Fatal(st)
	}
	r := result(t, s.request("resources/read", map[string]any{"uri": uri}))
	if !strings.Contains(dig(r, "contents", 0, "text").(string), "acme-docs") || len(e.spawns("acme")) != 2 {
		t.Fatal("the first read should start it once")
	}
}

func writeSkill(t *testing.T, dir, name, descYAML, body string) {
	os.MkdirAll(dir, 0o755)
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(fmt.Sprintf("---\nname: %s\ndescription: %s\n---\n%s", name, descYAML, body)), 0o644); err != nil {
		t.Fatal(err)
	}
}

// Local skill folders: listed with sha256 digests, read as text or blob,
// browsed by directory, nothing outside the skill readable, and changes
// noticed.
func TestLocalFolderSkills(t *testing.T) {
	e := newEnv(t)
	skillsDir := filepath.Join(e.root, "skills")
	notes := filepath.Join(skillsDir, "notes")
	writeSkill(t, notes, "notes", ">\n  Keep notes\n  tidy.", "# Notes\n")
	os.MkdirAll(filepath.Join(notes, "references/deep"), 0o755)
	os.MkdirAll(filepath.Join(notes, "assets"), 0o755)
	os.WriteFile(filepath.Join(notes, "references/a.md"), []byte("A file\n"), 0o644)
	os.WriteFile(filepath.Join(notes, "references/deep/b.md"), []byte("B file\n"), 0o644)
	png := []byte{0x89, 'P', 'N', 'G', 0, 0xff, 0x10}
	os.WriteFile(filepath.Join(notes, "assets/pic.png"), png, 0o644)
	os.WriteFile(filepath.Join(e.root, "outside.md"), []byte("secret\n"), 0o644)
	os.Symlink(filepath.Join(e.root, "outside.md"), filepath.Join(notes, "escape.md"))
	writeSkill(t, filepath.Join(skillsDir, "wrong-folder"), "other-name", "Mismatched.", "")

	// No skill source: no extension.
	e.writeConfig(e.fake("alpha", []string{"echo"}))
	e.startDaemon()
	before := e.shim()
	if init := before.initialize(); dig(init, "result", "capabilities", "extensions") != nil {
		t.Fatal(init)
	}

	// Added through the CLI, as a UI would.
	if r := e.cli("skills", "folders", "add", skillsDir); r["exitError"] != nil {
		t.Fatal(r)
	}
	waitFor(t, "the local skill", func() bool { return num(dig(e.cli("status"), "skills")) == 1 })
	s := e.shim()
	if init := s.initialize(); dig(init, "result", "capabilities", "extensions", ext, "directoryRead") != true {
		t.Fatal(init)
	}
	list := allSkills(t, s)
	if !slices.Equal(uris(list), []string{"skill://notes/SKILL.md"}) {
		t.Fatal(uris(list))
	}
	entry := list[0].(map[string]any)
	if dig(entry, "frontmatter", "name") != "notes" || dig(entry, "frontmatter", "description") != "Keep notes tidy.\n" || entry["_meta"] != nil {
		t.Fatal(entry)
	}
	if !slices.Equal(uris(entry["resources"]), []string{"skill://notes/SKILL.md", "skill://notes/assets/pic.png", "skill://notes/references/a.md", "skill://notes/references/deep/b.md"}) {
		t.Fatal(uris(entry["resources"]))
	}
	if d, size := digestOf(t, entry, "skill://notes/references/a.md"); d != sha([]byte("A file\n")) || size != 7 {
		t.Fatal(d, size)
	}
	if got := result(t, s.request("skills/get", map[string]any{"uri": "skill://notes/SKILL.md"})); fmt.Sprint(got["skill"]) != fmt.Sprint(entry) {
		t.Fatal(got)
	}
	r := result(t, s.request("resources/read", map[string]any{"uri": "skill://notes/references/a.md"}))
	if fmt.Sprint(dig(r, "contents", 0)) != fmt.Sprint(map[string]any{"uri": "skill://notes/references/a.md", "mimeType": "text/markdown", "text": "A file\n"}) || num(r["ttlMs"]) != 60000 {
		t.Fatal(r)
	}
	c := dig(result(t, s.request("resources/read", map[string]any{"uri": "skill://notes/assets/pic.png"})), "contents", 0).(map[string]any)
	if c["mimeType"] != "image/png" || c["blob"] != base64.StdEncoding.EncodeToString(png) {
		t.Fatal(c)
	}
	d := result(t, s.request("resources/directory/read", map[string]any{"uri": "skill://notes"}))
	if !slices.Equal(names(d["resources"]), []string{"SKILL.md", "assets", "references"}) {
		t.Fatal(d)
	}
	d = result(t, s.request("resources/directory/read", map[string]any{"uri": "skill://notes/references"}))
	if !slices.Equal(names(d["resources"]), []string{"a.md", "deep"}) || dig(d, "resources", 1, "mimeType") != "inode/directory" {
		t.Fatal(d)
	}
	d = result(t, s.request("resources/directory/read", map[string]any{"uri": "skill://notes/references/deep/"}))
	if !slices.Equal(uris(d["resources"]), []string{"skill://notes/references/deep/b.md"}) {
		t.Fatal(d)
	}
	// Nothing outside the skill's folder, and only SKILL.md is a skill.
	for _, bad := range []string{"skill://notes/../outside.md", "skill://notes/references/../../outside.md", "skill://notes/escape.md", "skill://notes/./SKILL.md", "skill://notes//SKILL.md", "skill://notes", "skill://other-name/SKILL.md"} {
		if errorCode(t, s.request("resources/read", map[string]any{"uri": bad})) != -32602 {
			t.Fatal(bad)
		}
	}
	for _, mu := range [][2]string{{"skills/get", "skill://notes/references/a.md"}, {"skills/get", "skill://wrong-folder/SKILL.md"}, {"resources/directory/read", "skill://notes/SKILL.md"}, {"resources/directory/read", "skill://notes/../.."}, {"resources/directory/read", "skill://missing"}} {
		if errorCode(t, s.request(mu[0], map[string]any{"uri": mu[1]})) != -32602 {
			t.Fatal(mu)
		}
	}
	// New and edited skills are noticed.
	s.clearSeen()
	writeSkill(t, filepath.Join(skillsDir, "later"), "later", "Added later.", "")
	if s.take(isMethod("notifications/skills/list_changed"), timeout) == nil {
		t.Fatal("no list_changed for a new skill")
	}
	if got := uris(allSkills(t, s)); !slices.Equal(got, []string{"skill://later/SKILL.md", "skill://notes/SKILL.md"}) {
		t.Fatal(got)
	}
	os.WriteFile(filepath.Join(notes, "references/a.md"), []byte("A file, edited\n"), 0o644)
	waitFor(t, "the edited digest", func() bool {
		dg, _ := digestOf(t, find(t, allSkills(t, s), "skill://notes/SKILL.md"), "skill://notes/references/a.md")
		return dg == sha([]byte("A file, edited\n"))
	})
}

// A local skill and servers' skills with the same name stay apart, even
// when two server names make the same slug.
func TestLocalAndServerSkillNamesDoNotCollide(t *testing.T) {
	e := newEnv(t)
	skillsDir := filepath.Join(e.root, "skills")
	writeSkill(t, filepath.Join(skillsDir, "acme-docs"), "acme-docs", "Local docs.", "local copy\n")
	e.writeConfigDoc(map[string]any{
		"servers": []any{e.fake("acme", nil, "--skills", "acme-docs"), e.fake("Acme", nil, "--skills", "acme-docs")},
		"skills":  []any{skillsDir},
	})
	e.startDaemon()
	s := e.shim()
	s.initialize()
	list := allSkills(t, s)
	all := uris(list)
	seen := map[string]bool{}
	for _, u := range all {
		seen[u] = true
	}
	if len(all) != 3 || len(seen) != 3 || all[0] != "skill://acme-docs/SKILL.md" || !seen["skill://acme.connector/acme-docs/SKILL.md"] {
		t.Fatal(all)
	}
	r := result(t, s.request("resources/read", map[string]any{"uri": "skill://acme-docs/SKILL.md"}))
	if !strings.Contains(dig(r, "contents", 0, "text").(string), "local copy") {
		t.Fatal(r)
	}
	for _, raw := range list[1:] {
		entry := raw.(map[string]any)
		server := dig(entry, "_meta", "io.mcp-hub/server", "name").(string)
		r := result(t, s.request("resources/read", map[string]any{"uri": entry["uri"]}))
		if txt := dig(r, "contents", 0, "text").(string); !strings.Contains(txt, "from "+server+".") {
			t.Fatalf("%v answered by the wrong server: %s", entry["uri"], txt)
		}
	}
}

// skills/list and directory reads page with laravel-style cursors, and the
// hub follows a server's own pages.
func TestSkillsPagination(t *testing.T) {
	e := newEnv(t)
	e.writeConfig(e.fake("acme", nil, "--skills", "a1,a2,a3,a4,a5", "--skills-page", "2"))
	e.startDaemon()
	s := e.shim()
	s.initialize()
	if len(allSkills(t, s)) != 5 {
		t.Fatal("the hub didn't follow the server's pages")
	}
	var seen []string
	var cursor any
	pages := 0
	for {
		params := map[string]any{"per_page": 2}
		if cursor != nil {
			params["cursor"] = cursor
		}
		res := result(t, s.request("skills/list", params))
		if pages == 0 && res["nextCursor"] != "eyJvZmZzZXQiOjJ9" {
			t.Fatal(res["nextCursor"])
		}
		seen = append(seen, uris(res["skills"])...)
		pages++
		if cursor = res["nextCursor"]; cursor == nil {
			break
		}
	}
	if pages != 3 || len(seen) != 5 {
		t.Fatal(pages, seen)
	}
	var kids []string
	cursor = nil
	for {
		params := map[string]any{"uri": "skill://acme.connector/a1", "per_page": 1}
		if cursor != nil {
			params["cursor"] = cursor
		}
		res := result(t, s.request("resources/directory/read", params))
		kids = append(kids, names(res["resources"])...)
		if cursor = res["nextCursor"]; cursor == nil {
			break
		}
	}
	if !slices.Equal(kids, []string{"SKILL.md", "assets", "references"}) {
		t.Fatal(kids)
	}
}

// Skills can be turned off and on by id, a folder skill's or a server's;
// turned-off skills leave the list and can't be read.
func TestSkillsCanBeTurnedOffAndOn(t *testing.T) {
	e := newEnv(t)
	skillsDir := filepath.Join(e.root, "skills")
	writeSkill(t, filepath.Join(skillsDir, "notes"), "notes", "Notes.", "# Notes\n")
	e.writeConfigDoc(map[string]any{
		"servers": []any{e.fake("acme", []string{"echo"}, "--skills", "acme-docs,other")},
		"skills":  []any{skillsDir},
	})
	e.startDaemon()
	s := e.shim()
	s.initialize()
	if got := uris(allSkills(t, s)); len(got) != 3 {
		t.Fatal(got)
	}
	rep := e.cli("skills")
	ids := []string{}
	for _, sk := range rep["skills"].([]any) {
		ids = append(ids, dig(sk, "id").(string))
	}
	slices.Sort(ids)
	if !slices.Equal(ids, []string{"acme/acme-docs", "acme/other", "notes"}) {
		t.Fatal(ids)
	}

	s.clearSeen()
	if r := e.cli("skills", "disable", "acme/acme-docs"); r["exitError"] != nil {
		t.Fatal(r)
	}
	if r := e.cli("skills", "disable", "notes"); r["exitError"] != nil {
		t.Fatal(r)
	}
	if s.take(isMethod("notifications/skills/list_changed"), timeout) == nil {
		t.Fatal("no list_changed")
	}
	waitFor(t, "the skills to leave", func() bool { return len(allSkills(t, s)) == 1 })
	if got := uris(allSkills(t, s)); !slices.Equal(got, []string{"skill://acme.connector/other/SKILL.md"}) {
		t.Fatal(got)
	}
	for _, uri := range []string{"skill://acme.connector/acme-docs/SKILL.md", "skill://notes/SKILL.md"} {
		if errorCode(t, s.request("resources/read", map[string]any{"uri": uri})) != -32602 {
			t.Fatal(uri)
		}
		if errorCode(t, s.request("skills/get", map[string]any{"uri": uri})) != -32602 {
			t.Fatal(uri)
		}
	}
	for _, sk := range e.cli("skills")["skills"].([]any) {
		id := dig(sk, "id")
		if on := dig(sk, "enabled") == true; on == (id == "acme/acme-docs" || id == "notes") {
			t.Fatalf("%v enabled=%v", id, on)
		}
	}
	e.cli("skills", "enable", "notes")
	waitFor(t, "notes to come back", func() bool { return len(allSkills(t, s)) == 2 })
}

// Skill folders an embedding app ships are served by default, reported as
// built in (kind "app"), turned off and on with skills set --hub, and
// can't be removed like configured folders.
func TestBuiltinSkillFolders(t *testing.T) {
	e := newEnv(t)
	shipped := filepath.Join(e.root, "App.app", "Contents", "Resources", "Skills")
	writeSkill(t, filepath.Join(shipped, "appskill"), "appskill", "Ships with the app.", "# appskill\n")
	e.bin = embedBin
	e.extra = []string{"EMBED_SKILL_FOLDERS=" + shipped}
	e.writeConfig(e.fake("echo", []string{"echo"}))
	e.startDaemon()
	s := e.shim()
	s.initialize()
	served := func() bool {
		for _, x := range dig(s.request("skills/list", map[string]any{}), "result", "skills").([]any) {
			if strings.Contains(fmt.Sprint(dig(x, "uri")), "appskill") {
				return true
			}
		}
		return false
	}
	if !served() {
		t.Fatal("the app's skill isn't served")
	}
	rep := e.cli("skills")
	var info map[string]any
	for _, x := range rep["skills"].([]any) {
		if dig(x, "name") == "appskill" {
			info = x.(map[string]any)
		}
	}
	if info == nil || info["builtin"] != true || info["kind"] != "app" || info["enabled"] != true {
		t.Fatalf("report: %v", rep["skills"])
	}
	if f := dig(rep, "folders", 0); dig(f, "builtin") != true {
		t.Fatalf("folders: %v", rep["folders"])
	}
	if r := e.cli("skills", "set", "appskill", "--hub", "off"); r["exitError"] != nil {
		t.Fatal(r)
	}
	waitFor(t, "the app's skill to stop being served", func() bool { return !served() })
	if r := e.cli("skills", "set", "appskill", "--hub", "on"); r["exitError"] != nil {
		t.Fatal(r)
	}
	waitFor(t, "the app's skill to be served again", served)
	if r := e.cli("skills", "folders", "remove", shipped); r["error"] == nil {
		t.Fatalf("removed a built-in folder: %v", r)
	}
	if b, _ := os.ReadFile(e.configFile()); strings.Contains(string(b), "Resources/Skills") {
		t.Fatalf("the built-in folder went into the config: %s", b)
	}
}

// skills show reads a skill a server serves, by its URI or --server and
// name, through the hub, starting the hub when it isn't running.
func TestShowAServersSkill(t *testing.T) {
	e := newEnv(t)
	e.writeConfig(e.fake("docs", []string{"echo"}, "--skills", "alpha"))
	e.startDaemon()
	s := e.shim()
	s.initialize()
	uri := ""
	for _, x := range e.cli("skills")["skills"].([]any) {
		if dig(x, "source") == "server" && dig(x, "name") == "alpha" {
			uri, _ = dig(x, "uri").(string)
		}
	}
	if !strings.HasPrefix(uri, "skill://") {
		t.Fatalf("no server skill listed: %v", e.cli("skills")["skills"])
	}
	check := func(r map[string]any) {
		t.Helper()
		files := fmt.Sprint(r["files"])
		if !strings.Contains(fmt.Sprint(r["content"]), "Fake skill alpha from docs") || r["server"] != "docs" || r["uri"] != uri ||
			!strings.Contains(files, "references/guide.md") || !strings.Contains(files, "assets/logo.png") {
			t.Fatalf("show: %v", r)
		}
	}
	check(e.cli("skills", "show", uri))
	check(e.cli("skills", "show", "--server", "docs", "alpha"))
	if r := e.cli("skills", "show", "--server", "docs", "nope"); r["error"] == nil {
		t.Fatal(r)
	}
	s.close()
	e.stopDaemon()
	check(e.cli("skills", "show", uri))
	e.cli("stop")
}
