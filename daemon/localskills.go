package daemon

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// The hub's own skills, from the skill folders the config lists: each
// folder holds skill folders, each with a SKILL.md. They're served as
// skill://{name}/{path} with ai-hub's entry shape and sha256:<hex> digests.
//
// A skill's name comes from its frontmatter and must match its folder's
// name (as the Agent Skills format asks). Files are read only from inside
// the skill's folder: a symlink is followed only when its target resolves
// inside the same skill folder, and hidden files (.git, .DS_Store) are left
// out.

const (
	maxSkillFiles     = 1000
	maxSkillFileBytes = 10 * 1024 * 1024
	maxSkillDepth     = 16
	// maxFrontmatter: frontmatter is copied into every skills/list entry.
	maxFrontmatter = 8 * 1024
)

// frontmatterBlock is the YAML between the leading --- lines.
func frontmatterBlock(md string) (string, bool) {
	rest, ok := strings.CutPrefix(md, "---\n")
	if !ok {
		if rest, ok = strings.CutPrefix(md, "---\r\n"); !ok {
			return "", false
		}
	}
	offset := 0
	for _, line := range strings.SplitAfter(rest, "\n") {
		if strings.TrimRight(line, "\r\n") == "---" {
			// Keep the last line's break: a block scalar (description: >)
			// ends with one, as ai-hub reads it.
			return rest[:offset], true
		}
		offset += len(line)
	}
	return "", false
}

// parseFrontmatter reads and checks a SKILL.md's frontmatter against the
// Agent Skills rules, as ai-hub does: name is 1-64 lowercase letters,
// digits and single hyphens; description is 1-1024 characters.
func parseFrontmatter(md string) (map[string]any, error) {
	block, ok := frontmatterBlock(md)
	if !ok {
		return nil, errors.New("SKILL.md must start with YAML frontmatter between --- lines")
	}
	if len(block) > maxFrontmatter {
		return nil, errors.New("SKILL.md frontmatter is larger than 8 KB")
	}
	var data map[string]any
	if err := yaml.Unmarshal([]byte(block), &data); err != nil {
		return nil, fmt.Errorf("SKILL.md frontmatter is not valid YAML: %v", err)
	}
	if data == nil {
		return nil, errors.New("SKILL.md frontmatter is not valid YAML: it must be a mapping of keys to values")
	}
	data = jsonSafe(data).(map[string]any)
	name, _ := data["name"].(string)
	if !validSkillName(name) {
		return nil, errors.New("the skill name must be 1-64 lowercase letters, numbers and single hyphens")
	}
	desc, _ := data["description"].(string)
	if strings.TrimSpace(desc) == "" {
		return nil, fmt.Errorf("skill %s needs a description in its frontmatter", name)
	}
	if utf8.RuneCountInString(desc) > 1024 {
		return nil, fmt.Errorf("skill %s description is longer than 1024 characters", name)
	}
	return data, nil
}

// jsonSafe turns what YAML decodes into what JSON encodes (maps with
// non-string keys, timestamps).
func jsonSafe(v any) any {
	switch t := v.(type) {
	case map[string]any:
		for k, x := range t {
			t[k] = jsonSafe(x)
		}
		return t
	case map[any]any:
		m := map[string]any{}
		for k, x := range t {
			m[fmt.Sprint(k)] = jsonSafe(x)
		}
		return m
	case []any:
		for i, x := range t {
			t[i] = jsonSafe(x)
		}
		return t
	case fmt.Stringer:
		return t.String()
	default:
		return v
	}
}

type localFile struct {
	Path   string // relative to the skill's folder, with /
	Size   int64
	SHA256 string
	Mime   string
}

// LocalSkill is one skill from a skill folder.
type LocalSkill struct {
	Name        string
	Dir         string // canonical path of the skill's folder
	Root        string // the configured folder it was found in
	Frontmatter map[string]any
	Files       []localFile // sorted by path
}

func (s *LocalSkill) uri(path string) string { return uriScheme + s.Name + "/" + path }

// entry is the SEP-2640 entry: frontmatter as written, and every file with
// the digest and size a host verifies before loading it.
func (s *LocalSkill) entry() map[string]any {
	res := make([]any, 0, len(s.Files))
	for _, f := range s.Files {
		res = append(res, map[string]any{"uri": s.uri(f.Path), "digest": "sha256:" + f.SHA256, "size": f.Size})
	}
	return map[string]any{"uri": s.uri("SKILL.md"), "frontmatter": s.Frontmatter, "resources": res}
}

// read is a listed file's URI, type and current bytes; ok is false for
// anything not listed, or that now resolves outside the skill's folder.
func (s *LocalSkill) read(path string) (uri, mime string, b []byte, ok bool) {
	for _, f := range s.Files {
		if f.Path != path {
			continue
		}
		full, err := filepath.EvalSymlinks(filepath.Join(s.Dir, f.Path))
		if err != nil || !within(full, s.Dir) {
			return "", "", nil, false
		}
		if fi, err := os.Stat(full); err != nil || !fi.Mode().IsRegular() {
			return "", "", nil, false
		}
		b, err := os.ReadFile(full)
		if err != nil {
			return "", "", nil, false
		}
		return s.uri(f.Path), f.Mime, b, true
	}
	return "", "", nil, false
}

func (s *LocalSkill) children(folder string) []any {
	files := make([]fileType, len(s.Files))
	for i, f := range s.Files {
		files[i] = fileType{f.Path, f.Mime}
	}
	return dirChildren(files, uriScheme+s.Name, folder)
}

func within(path, root string) bool {
	return path == root || strings.HasPrefix(path, root+string(os.PathSeparator))
}

func uriSafe(name string) bool {
	if name == "" || strings.ContainsAny(name, "?#\\") {
		return false
	}
	for _, c := range name {
		if c < 0x20 || c == 0x7f {
			return false
		}
	}
	return true
}

func sortedDir(dir string) []os.DirEntry {
	entries, _ := os.ReadDir(dir) // ReadDir sorts by name
	return entries
}

type foundFile struct {
	rel, real string
}

func walkSkill(root, dir, rel string, depth int, visited map[string]bool, out *[]foundFile, skill string) {
	if depth > maxSkillDepth {
		logf("mcp-hub: skill %s: %s is nested too deep; skipped", skill, dir)
		return
	}
	for _, e := range sortedDir(dir) {
		name := e.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		relPath := name
		if rel != "" {
			relPath = rel + "/" + name
		}
		if !uriSafe(name) {
			logf("mcp-hub: skill %s: %s has a name a URI can't carry; skipped", skill, relPath)
			continue
		}
		real, err := filepath.EvalSymlinks(filepath.Join(dir, name))
		if err != nil {
			logf("mcp-hub: skill %s: %s is a broken link; skipped", skill, relPath)
			continue
		}
		if !within(real, root) {
			logf("mcp-hub: skill %s: %s points outside the skill's folder; skipped", skill, relPath)
			continue
		}
		fi, err := os.Stat(real)
		if err != nil {
			continue
		}
		switch {
		case fi.IsDir():
			if !visited[real] {
				visited[real] = true
				walkSkill(root, real, relPath, depth+1, visited, out, skill)
			}
		case fi.Mode().IsRegular():
			if fi.Size() > maxSkillFileBytes {
				logf("mcp-hub: skill %s: %s is larger than 10 MB; skipped", skill, relPath)
				continue
			}
			if len(*out) >= maxSkillFiles {
				logf("mcp-hub: skill %s: more than %d files; the rest are skipped", skill, maxSkillFiles)
				return
			}
			*out = append(*out, foundFile{relPath, real})
		}
	}
}

// loadSkill reads one skill folder. Errors say why it's skipped.
func loadSkill(dir string) (*LocalSkill, error) {
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, fmt.Errorf("can't open it: %v", err)
	}
	root, _ = filepath.Abs(root)
	md, err := filepath.EvalSymlinks(filepath.Join(root, "SKILL.md"))
	if err != nil {
		return nil, errors.New("it has no SKILL.md")
	}
	if fi, err := os.Stat(md); err != nil || !fi.Mode().IsRegular() || !within(md, root) {
		return nil, errors.New("its SKILL.md is not a file inside the folder")
	}
	text, err := os.ReadFile(md)
	if err != nil {
		return nil, fmt.Errorf("can't read SKILL.md: %v", err)
	}
	fm, err := parseFrontmatter(string(text))
	if err != nil {
		return nil, err
	}
	name := fm["name"].(string)
	if folder := filepath.Base(dir); folder != name {
		return nil, fmt.Errorf("its frontmatter names it %q, but its folder is %q; they must match", name, folder)
	}
	var found []foundFile
	walkSkill(root, root, "", 0, map[string]bool{root: true}, &found, name)
	files := make([]localFile, 0, len(found))
	for _, f := range found {
		b, err := os.ReadFile(f.real)
		if err != nil {
			continue
		}
		sum := sha256.Sum256(b)
		files = append(files, localFile{Path: f.rel, Size: int64(len(b)), SHA256: hex.EncodeToString(sum[:]), Mime: mimeFor(f.rel)})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	return &LocalSkill{Name: name, Dir: root, Frontmatter: fm, Files: files}, nil
}

// LocalSkills are the skills found in the configured folders.
type LocalSkills struct {
	Skills map[string]*LocalSkill
	Order  []string // names, sorted
}

// scanSkills reads every skill in roots (each a folder of skill folders).
// When two skills share a name, the first (in root order, then folder
// order) wins.
func scanSkills(roots []string) *LocalSkills {
	out := &LocalSkills{Skills: map[string]*LocalSkill{}}
	for _, root := range roots {
		if fi, err := os.Stat(root); err != nil || !fi.IsDir() {
			logf("mcp-hub: skill folder %s doesn't exist", root)
			continue
		}
		for _, e := range sortedDir(root) {
			name := e.Name()
			path := filepath.Join(root, name)
			if strings.HasPrefix(name, ".") {
				continue
			}
			if fi, err := os.Stat(path); err != nil || !fi.IsDir() {
				continue
			}
			if _, err := os.Stat(filepath.Join(path, "SKILL.md")); err != nil {
				continue
			}
			skill, err := loadSkill(path)
			if err != nil {
				logf("mcp-hub: skipping skill %s: %v", path, err)
				continue
			}
			if prev, dup := out.Skills[skill.Name]; dup {
				if prev.Dir == skill.Dir {
					continue // the same folder, reached by a link too
				}
				logf("mcp-hub: skill %s in %s has the same name as one found earlier; skipped", skill.Name, path)
				continue
			}
			skill.Root = root
			out.Skills[skill.Name] = skill
		}
	}
	for n := range out.Skills {
		out.Order = append(out.Order, n)
	}
	sort.Strings(out.Order)
	return out
}

// equal compares two scans by what agents would see.
func (l *LocalSkills) equal(o *LocalSkills) bool {
	if l == nil || o == nil {
		return l == o
	}
	if len(l.Order) != len(o.Order) {
		return false
	}
	for _, n := range l.Order {
		a, b := l.Skills[n], o.Skills[n]
		if b == nil || a.Dir != b.Dir || len(a.Files) != len(b.Files) {
			return false
		}
		for i := range a.Files {
			if a.Files[i] != b.Files[i] {
				return false
			}
		}
		if !bytes.Equal(mustJSON(a.Frontmatter), mustJSON(b.Frontmatter)) {
			return false
		}
	}
	return true
}

// skillsSignature is a cheap fingerprint of the folders' names, sizes and
// mtimes, to notice changes without reading and hashing every file.
func skillsSignature(roots []string) uint64 {
	var acc bytes.Buffer
	var sign func(dir string, depth int)
	sign = func(dir string, depth int) {
		if depth > maxSkillDepth {
			return
		}
		for _, e := range sortedDir(dir) {
			p := filepath.Join(dir, e.Name())
			acc.WriteString(p)
			if fi, err := os.Stat(p); err == nil {
				fmt.Fprintf(&acc, "|%d|%d", fi.Size(), fi.ModTime().UnixNano())
				if fi.IsDir() {
					sign(p, depth+1)
				}
			}
			acc.WriteByte(0)
		}
	}
	for _, r := range roots {
		acc.WriteString(r)
		acc.WriteByte(1)
		sign(r, 0)
	}
	return fnv64(acc.Bytes())
}
