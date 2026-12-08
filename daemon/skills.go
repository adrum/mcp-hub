package daemon

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"
)

// Skills over MCP (SEP-2640): the wire format the hub serves, matching
// Reusser's ai-hub gateway.
//
//   - The hub's own skills (from local skill folders) are
//     skill://{name}/{path}.
//   - A server's skills move under that server's own authority,
//     skill://{slug}.connector/..., as ai-hub does for its connectors:
//
//     skill://acme-docs/SKILL.md     on acme  ->  skill://acme.connector/acme-docs/SKILL.md
//     github://repo/review/SKILL.md  on gh    ->  skill://gh.connector/~github/repo/review/SKILL.md
//
//     Only the prefix changes, so a skill's relative links, its name (last
//     folder) and every digest still hold. Hub skill names can't contain a
//     dot, so a server's skills never collide with the hub's own.

const (
	SkillsExtension = "io.modelcontextprotocol/skills"
	uriScheme       = "skill://"
	authoritySuffix = ".connector"
	directoryMime   = "inode/directory"
	// dynamicResources marks a skill whose files aren't listed; any file in
	// its folder may be read.
	dynamicResources = "dynamic"
	// metaKey is the provenance the hub adds to a server's skill entries,
	// under its own reverse-domain prefix as SEP-2640 asks.
	metaKey      = "com.austindrummond.mcp-hub/server"
	schemeMarker = '~'
	// pageSize: lists go out whole unless a client asks for smaller pages.
	pageSize = 1000
	// maxPages a server's paginated list is followed for.
	maxPages = 100
)

func withCacheHints(v map[string]any) map[string]any {
	v["ttlMs"] = 60000
	v["cacheScope"] = "private"
	return v
}

func skillsExtension(caps map[string]any) map[string]any {
	ext, _ := caps["extensions"].(map[string]any)
	e, _ := ext[SkillsExtension].(map[string]any)
	return e
}

func directoryRead(caps map[string]any) bool {
	e := skillsExtension(caps)
	b, _ := e["directoryRead"].(bool)
	return b
}

// validSkillName: 1-64 lowercase letters, digits and single hyphens.
func validSkillName(name string) bool {
	return len(name) >= 1 && len(name) <= 64 && validSlug(name)
}

func validSlug(s string) bool {
	if s == "" {
		return false
	}
	for _, part := range strings.Split(s, "-") {
		if part == "" {
			return false
		}
		for i := 0; i < len(part); i++ {
			c := part[i]
			if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')) {
				return false
			}
		}
	}
	return true
}

func validScheme(s string) bool {
	if s == "" || !(s[0] >= 'a' && s[0] <= 'z') {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '+' || c == '.' || c == '-') {
			return false
		}
	}
	return true
}

func badSegments(path string) bool {
	for _, s := range strings.Split(path, "/") {
		if s == "" || s == "." || s == ".." {
			return true
		}
	}
	return false
}

// parseHubURI splits skill://{name}/{path} (a hub skill). path is "" for
// the skill's root and never ends in a slash.
func parseHubURI(uri string) (name, path string, ok bool) {
	rest, found := strings.CutPrefix(uri, uriScheme)
	if !found {
		return "", "", false
	}
	rest = strings.TrimRight(rest, "/")
	name, path, _ = strings.Cut(rest, "/")
	if !validSkillName(name) || (path != "" && badSegments(path)) {
		return "", "", false
	}
	return name, path, true
}

// splitURI is a URI's scheme and the rest, when it has no empty, . or ..
// segment, query or fragment, so nothing can climb out of a server's prefix.
func splitURI(uri string) (scheme, rest string, ok bool) {
	scheme, rest, found := strings.Cut(uri, "://")
	if !found || scheme == "" || strings.ContainsAny(scheme, "/?#:") {
		return "", "", false
	}
	if rest == "" || strings.ContainsAny(rest, "?#") {
		return "", "", false
	}
	scheme = strings.ToLower(scheme)
	rest = strings.TrimRight(rest, "/")
	if !validScheme(scheme) || rest == "" || badSegments(rest) {
		return "", "", false
	}
	// A marker-led first segment of a skill:// URI would read back as another scheme.
	if scheme == "skill" && rest[0] == schemeMarker {
		return "", "", false
	}
	return scheme, rest, true
}

// toHub is the hub URI for a server's resource ("" when it can't be
// carried safely).
func toHub(slug, upstream string) string {
	scheme, rest, ok := splitURI(upstream)
	if !ok || !validSlug(slug) {
		return ""
	}
	path := rest
	if scheme != "skill" {
		path = string(schemeMarker) + scheme + "/" + rest
	}
	return uriScheme + slug + authoritySuffix + "/" + path
}

// parseServerURI is the server slug and the server's own URI behind a hub
// URI. ok is false for anything else, hub skills included.
func parseServerURI(uri string) (slug, upstream string, ok bool) {
	after, found := strings.CutPrefix(uri, uriScheme)
	if !found {
		return "", "", false
	}
	authority, rest, _ := strings.Cut(after, "/")
	slug, found = strings.CutSuffix(authority, authoritySuffix)
	rest = strings.TrimRight(rest, "/")
	if !found || !validSlug(slug) || rest == "" {
		return "", "", false
	}
	if marked, isMarked := strings.CutPrefix(rest, string(schemeMarker)); isMarked {
		scheme, path, _ := strings.Cut(marked, "/")
		upstream = scheme + "://" + path
	} else {
		upstream = uriScheme + rest
	}
	if _, _, valid := splitURI(upstream); !valid {
		return "", "", false
	}
	return slug, upstream, true
}

// directoryOf is the folder a SKILL.md sits in: what relative links resolve
// against.
func directoryOf(uri string) string {
	if i := strings.LastIndex(uri, "/"); i >= 0 {
		return uri[:i]
	}
	return ""
}

func uriContains(folder, uri string) bool {
	return uri == folder || strings.HasPrefix(uri, folder+"/")
}

// slugFor is a server name as a URI authority label: lowercase letters,
// digits and single hyphens.
func slugFor(name string) string {
	var b strings.Builder
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case isAlnum(c):
			b.WriteByte(toLower(c))
		case !strings.HasSuffix(b.String(), "-"):
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "server"
	}
	return out
}

func toLower(c byte) byte {
	if c >= 'A' && c <= 'Z' {
		return c + 32
	}
	return c
}

// assignSlugs gives server names their slugs, in order. Names are taken in
// sorted order; when two map to the same slug, the later one gets a hash.
func assignSlugs(names []string) []string {
	order := make([]int, len(names))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool { return names[order[a]] < names[order[b]] })
	used := map[string]bool{}
	out := make([]string, len(names))
	for _, i := range order {
		base := slugFor(names[i])
		slug := base
		for n := 0; used[slug]; n++ {
			slug = fmt.Sprintf("%s-%08x", base, uint32(fnv64([]byte(fmt.Sprintf("%s\x00%d", names[i], n)))))
		}
		used[slug] = true
		out[i] = slug
	}
	return out
}

func validDigest(d string) bool {
	h, ok := strings.CutPrefix(d, "sha256:")
	if !ok || len(h) != 64 {
		return false
	}
	for i := 0; i < len(h); i++ {
		c := h[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func asUint(v any) (int64, bool) {
	switch n := v.(type) {
	case json.Number:
		i, err := n.Int64()
		return i, err == nil && i >= 0
	case float64:
		return int64(n), n >= 0 && n == float64(int64(n))
	case int:
		return int64(n), n >= 0
	case int64:
		return n, n >= 0
	}
	return 0, false
}

// keepSkillEntry is a server's skill entry as the hub keeps it, or why it's
// skipped (it breaks the spec in a way a client would refuse anyway).
func keepSkillEntry(entry any) (map[string]any, error) {
	e, _ := entry.(map[string]any)
	uri, _ := e["uri"].(string)
	fm, _ := e["frontmatter"].(map[string]any)
	name, _ := fm["name"].(string)
	if !strings.HasSuffix(uri, "/SKILL.md") {
		return nil, fmt.Errorf("its uri is not a SKILL.md")
	}
	if fm == nil || name == "" {
		return nil, fmt.Errorf("its frontmatter has no name")
	}
	folder := directoryOf(uri)
	if folder[strings.LastIndex(folder, "/")+1:] != name {
		return nil, fmt.Errorf("its folder is not named after the skill")
	}
	if _, _, ok := splitURI(uri); !ok {
		return nil, fmt.Errorf("its uri cannot be served safely")
	}
	var resources any
	switch r := e["resources"].(type) {
	case string:
		if r != dynamicResources {
			return nil, fmt.Errorf("its resources are malformed")
		}
		resources = dynamicResources
	case []any:
		kept := []any{}
		for _, item := range r {
			m, _ := item.(map[string]any)
			u, _ := m["uri"].(string)
			d, _ := m["digest"].(string)
			size, okSize := asUint(m["size"])
			if _, _, okURI := splitURI(u); !okURI || !validDigest(d) || !okSize {
				return nil, fmt.Errorf("its resources are malformed")
			}
			kept = append(kept, map[string]any{"uri": u, "digest": d, "size": size})
		}
		resources = kept
	default:
		return nil, fmt.Errorf("its resources are malformed")
	}
	out := map[string]any{"uri": uri, "frontmatter": fm, "resources": resources}
	if meta, ok := e["_meta"].(map[string]any); ok && len(meta) > 0 {
		out["_meta"] = meta
	}
	return out, nil
}

// keepSkillEntries keeps every entry worth keeping; when two share a URI
// the first stands. Skipped entries come back with the reason.
func keepSkillEntries(entries []any) (kept []any, skipped [][2]string) {
	seen := map[string]bool{}
	kept = []any{}
	for _, e := range entries {
		k, err := keepSkillEntry(e)
		if err != nil {
			m, _ := e.(map[string]any)
			u, _ := m["uri"].(string)
			if u == "" {
				u = "?"
			}
			skipped = append(skipped, [2]string{u, err.Error()})
			continue
		}
		u := k["uri"].(string)
		if !seen[u] {
			seen[u] = true
			kept = append(kept, k)
		}
	}
	return kept, skipped
}

// servedSkill is a server's kept entry as sessions see it: every URI under
// the server's prefix, and the server named in _meta.
func servedSkill(slug, server string, entry map[string]any) map[string]any {
	uri, _ := entry["uri"].(string)
	var resources any = dynamicResources
	if list, ok := entry["resources"].([]any); ok {
		mapped := make([]any, 0, len(list))
		for _, r := range list {
			m, _ := r.(map[string]any)
			c := map[string]any{}
			for k, v := range m {
				c[k] = v
			}
			u, _ := m["uri"].(string)
			c["uri"] = toHub(slug, u)
			mapped = append(mapped, c)
		}
		resources = mapped
	}
	meta := map[string]any{}
	if m, ok := entry["_meta"].(map[string]any); ok {
		for k, v := range m {
			meta[k] = v
		}
	}
	meta[metaKey] = map[string]any{"slug": slug, "name": server, "uri": uri}
	return map[string]any{
		"uri":         toHub(slug, uri),
		"frontmatter": entry["frontmatter"],
		"resources":   resources,
		"_meta":       meta,
	}
}

// skillCovers says whether a server URI is one this skill lets a client
// read: a listed file, or for a dynamic skill, anything in its folder.
func skillCovers(entry map[string]any, upstream string) bool {
	uri, _ := entry["uri"].(string)
	if list, ok := entry["resources"].([]any); ok {
		for _, r := range list {
			if m, _ := r.(map[string]any); m["uri"] == upstream {
				return true
			}
		}
		return false
	}
	return upstream == uri || strings.HasPrefix(upstream, directoryOf(uri)+"/")
}

func skillInFolder(entry map[string]any, upstream string) bool {
	uri, _ := entry["uri"].(string)
	return uriContains(directoryOf(uri), upstream)
}

func skillName(entry map[string]any) string {
	fm, _ := entry["frontmatter"].(map[string]any)
	n, _ := fm["name"].(string)
	return n
}

type fileType struct{ path, mime string }

// dirChildren are the direct children of folder (relative to the skill; ""
// for its root) among files, as resources/directory/read lists them.
// Folders come from file paths, so there are no empty ones.
func dirChildren(files []fileType, root, folder string) []any {
	prefix := ""
	if folder != "" {
		prefix = folder + "/"
	}
	out := map[string]map[string]any{}
	for _, f := range files {
		rest, ok := strings.CutPrefix(f.path, prefix)
		if !ok {
			continue
		}
		child, isDir := rest, false
		if i := strings.Index(rest, "/"); i >= 0 {
			child, isDir = rest[:i], true
		}
		if _, exists := out[child]; exists {
			continue
		}
		mime := f.mime
		if isDir {
			mime = directoryMime
		}
		out[child] = map[string]any{"uri": root + "/" + prefix + child, "name": child, "mimeType": mime}
	}
	keys := make([]string, 0, len(out))
	for k := range out {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	list := make([]any, 0, len(keys))
	for _, k := range keys {
		list = append(list, out[k])
	}
	return list
}

func cursorOffset(c any) int {
	s, ok := c.(string)
	if !ok {
		return 0
	}
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return 0
	}
	var v struct {
		Offset int `json:"offset"`
	}
	if json.Unmarshal(b, &v) != nil || v.Offset < 0 {
		return 0
	}
	return v.Offset
}

// pageCursor is base64 of {"offset":N}, like laravel/mcp's paginator.
func pageCursor(offset int) string {
	return base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf(`{"offset":%d}`, offset)))
}

// paginate is one page of items under key, from the request's cursor and
// per_page, with nextCursor when there's more.
func paginate(items []any, key string, params map[string]any) map[string]any {
	per := pageSize
	if n, ok := asUint(params["per_page"]); ok {
		per = int(n)
	}
	if per < 1 {
		per = 1
	}
	if per > pageSize {
		per = pageSize
	}
	start := cursorOffset(params["cursor"])
	end := min(start+per, len(items))
	page := []any{}
	if start < len(items) {
		page = items[start:end]
	}
	out := map[string]any{key: page}
	if len(items) > start+per {
		out["nextCursor"] = pageCursor(start + per)
	}
	return out
}

var mimeTypes = map[string]string{
	"md": "text/markdown", "markdown": "text/markdown", "txt": "text/plain", "csv": "text/csv",
	"html": "text/html", "htm": "text/html", "css": "text/css", "xml": "application/xml",
	"json": "application/json", "yaml": "application/yaml", "yml": "application/yaml",
	"toml": "application/toml", "py": "text/x-python", "sh": "application/x-sh",
	"js": "text/javascript", "mjs": "text/javascript", "ts": "text/x-typescript",
	"php": "text/x-php", "rb": "text/x-ruby", "sql": "application/sql", "svg": "image/svg+xml",
	"png": "image/png", "jpg": "image/jpeg", "jpeg": "image/jpeg", "gif": "image/gif",
	"webp": "image/webp", "pdf": "application/pdf", "zip": "application/zip",
}

var textTypes = map[string]bool{
	"application/json": true, "application/yaml": true, "application/toml": true,
	"application/xml": true, "application/x-sh": true, "application/sql": true, "image/svg+xml": true,
}

// mimeFor is a file's content type by extension (ai-hub's table).
func mimeFor(path string) string {
	file := path[strings.LastIndex(path, "/")+1:]
	ext := ""
	if i := strings.LastIndex(file, "."); i > 0 || (i == 0 && len(file) > 1) {
		ext = strings.ToLower(file[i+1:])
	}
	if t, ok := mimeTypes[ext]; ok {
		return t
	}
	return "application/octet-stream"
}

func isTextMime(m string) bool { return strings.HasPrefix(m, "text/") || textTypes[m] }

// fileContent is a resources/read content item for a file's bytes.
func fileContent(uri, mime string, b []byte) map[string]any {
	c := map[string]any{"uri": uri, "mimeType": mime}
	if isTextMime(mime) && utf8.Valid(b) {
		c["text"] = string(b)
	} else {
		c["blob"] = base64.StdEncoding.EncodeToString(b)
	}
	return c
}
