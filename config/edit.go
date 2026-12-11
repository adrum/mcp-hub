package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/adrum/mcp-hub/protocol"
)

// Doc is the config document being edited: the file's JSON object, so keys
// this version doesn't know survive an edit.
type Doc struct {
	m map[string]any
}

// Edit applies f to the config file under an exclusive lock and writes the
// result atomically (0600: env can hold API keys). A file that isn't valid
// JSON is refused rather than overwritten.
func Edit(path string, f func(d *Doc) error) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("can't create %s: %w", filepath.Dir(path), err)
	}
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("can't lock %s: %w", path, err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return fmt.Errorf("can't lock %s: %w", path, err)
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)

	text, err := ReadText(path)
	if err != nil {
		return err
	}
	d := &Doc{m: map[string]any{"version": 1, "servers": []any{}}}
	if strings.TrimSpace(string(text)) != "" {
		v, err := protocol.Decode(text)
		if err != nil {
			return fmt.Errorf("%s isn't valid JSON (%v). Fix it in a text editor first", Tilde(path), err)
		}
		switch t := v.(type) {
		case map[string]any:
			d.m = t
		case []any:
			// A bare list of entries: keep them under "servers".
			d.m["servers"] = t
		default:
			return fmt.Errorf("%s must hold an object", Tilde(path))
		}
	}
	if _, ok := d.m["servers"].([]any); !ok {
		if d.m["servers"] != nil {
			return fmt.Errorf(`"servers" in %s isn't a list`, Tilde(path))
		}
		d.m["servers"] = []any{}
	}
	if err := f(d); err != nil {
		return err
	}
	return WriteJSON(path, d.m)
}

// WriteJSON writes v as pretty JSON, atomically, readable only by the user.
func WriteJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	tmp := fmt.Sprintf("%s.tmp%d", path, os.Getpid())
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("can't write %s: %w", path, err)
	}
	if _, err = f.Write(b); err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		os.Remove(tmp)
		return fmt.Errorf("can't write %s: %w", path, err)
	}
	return nil
}

func (d *Doc) servers() []any {
	s, _ := d.m["servers"].([]any)
	return s
}

func entryName(v any) string {
	m, _ := v.(map[string]any)
	n, _ := m["name"].(string)
	return strings.TrimSpace(n)
}

// find returns the entry named name.
func (d *Doc) find(name string) (map[string]any, error) {
	for _, e := range d.servers() {
		if entryName(e) == name {
			if m, ok := e.(map[string]any); ok {
				return m, nil
			}
		}
	}
	return nil, fmt.Errorf("there's no server named %s", name)
}

// skills returns the "skills" object, converting the older list form.
func (d *Doc) skills() (map[string]any, error) {
	switch s := d.m["skills"].(type) {
	case nil:
		obj := map[string]any{"folders": []any{}, "disabled": []any{}}
		d.m["skills"] = obj
		return obj, nil
	case []any:
		obj := map[string]any{"folders": s, "disabled": []any{}}
		d.m["skills"] = obj
		return obj, nil
	case map[string]any:
		if s["folders"] == nil {
			s["folders"] = []any{}
		}
		if s["disabled"] == nil {
			s["disabled"] = []any{}
		}
		if _, ok := s["folders"].([]any); !ok {
			return nil, errors.New(`"skills.folders" isn't a list`)
		}
		if _, ok := s["disabled"].([]any); !ok {
			return nil, errors.New(`"skills.disabled" isn't a list`)
		}
		return s, nil
	default:
		return nil, errors.New(`"skills" isn't a list or an object`)
	}
}

// MARK: servers

// AddServer registers a server. It starts the first time an agent needs it.
func AddServer(path string, s Server) (string, error) {
	s.Name = strings.TrimSpace(s.Name)
	if s.Mode == "" {
		s.Mode = ModeShared
	}
	if s.Args == nil {
		s.Args = []string{}
	}
	if s.Env == nil {
		s.Env = map[string]string{}
	}
	entry := ServerValue(s)
	if _, err := ParseServer(entry); err != nil {
		return "", err
	}
	err := Edit(path, func(d *Doc) error {
		if _, err := d.find(s.Name); err == nil {
			return fmt.Errorf("there's already a server named %s", s.Name)
		}
		d.m["servers"] = append(d.servers(), entry)
		return nil
	})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Added %s. It starts the first time an agent needs it.", s.Name), nil
}

// UpdateServer changes some of a server's settings.
func UpdateServer(path, name string, p protocol.ServerPatch) (string, error) {
	err := Edit(path, func(d *Doc) error {
		e, err := d.find(name)
		if err != nil {
			return err
		}
		if p.Command != nil {
			e["command"] = *p.Command
			delete(e, "url")
		}
		if p.URL != nil {
			e["url"] = *p.URL
			delete(e, "command")
			delete(e, "args")
		}
		if len(p.SetHeader) > 0 || len(p.UnsetHeader) > 0 {
			h, _ := e["headers"].(map[string]any)
			if h == nil {
				h = map[string]any{}
			}
			for k, v := range p.SetHeader {
				h[k] = v
			}
			for _, k := range p.UnsetHeader {
				delete(h, k)
			}
			e["headers"] = h
		}
		if p.Args != nil {
			args := make([]any, len(*p.Args))
			for i, a := range *p.Args {
				args[i] = a
			}
			e["args"] = args
		}
		env, _ := e["env"].(map[string]any)
		if env == nil {
			env = map[string]any{}
		}
		if p.Env != nil {
			env = map[string]any{}
			for k, v := range *p.Env {
				env[k] = v
			}
		}
		for k, v := range p.SetEnv {
			env[k] = v
		}
		for _, k := range p.UnsetEnv {
			delete(env, k)
		}
		e["env"] = env
		if p.Cwd != nil {
			if *p.Cwd == "" {
				delete(e, "cwd")
			} else {
				e["cwd"] = *p.Cwd
			}
		}
		if p.Enabled != nil {
			e["enabled"] = *p.Enabled
		}
		if p.IdleTimeoutSecs != nil {
			if *p.IdleTimeoutSecs < 0 {
				return errors.New("the idle timeout can't be negative")
			}
			e["idleTimeoutSecs"] = *p.IdleTimeoutSecs
		}
		if p.Mode != nil {
			if !slices.Contains(Modes, *p.Mode) {
				return fmt.Errorf("the mode is shared, per-session or per-project, not %q", *p.Mode)
			}
			e["mode"] = *p.Mode
		}
		_, err = ParseServer(e)
		return err
	})
	if err != nil {
		return "", err
	}
	return "Updated " + name, nil
}

// RemoveServer takes a server out of the config.
func RemoveServer(path, name string) (string, error) {
	err := Edit(path, func(d *Doc) error {
		list := d.servers()
		kept := list[:0:0]
		for _, e := range list {
			if entryName(e) != name {
				kept = append(kept, e)
			}
		}
		if len(kept) == len(list) {
			return fmt.Errorf("there's no server named %s", name)
		}
		d.m["servers"] = kept
		return nil
	})
	if err != nil {
		return "", err
	}
	return "Removed " + name, nil
}

// SetServerEnabled turns a server on or off.
func SetServerEnabled(path, name string, on bool) (string, error) {
	if _, err := UpdateServer(path, name, protocol.ServerPatch{Enabled: &on}); err != nil {
		return "", err
	}
	if on {
		return "Turned on " + name, nil
	}
	return fmt.Sprintf("Turned off %s. Its tools leave every session.", name), nil
}

// MARK: skills

// AddSkillFolder adds a folder of skill folders.
func AddSkillFolder(path, folder string) (string, error) {
	folder = strings.TrimSpace(folder)
	if folder == "" {
		return "", errors.New("give a folder of skills")
	}
	dir := Expand(folder, filepath.Dir(path))
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		return "", fmt.Errorf("%s isn't a folder", Tilde(dir))
	}
	err := Edit(path, func(d *Doc) error {
		s, err := d.skills()
		if err != nil {
			return err
		}
		list := s["folders"].([]any)
		for _, x := range list {
			if folderOf(x) == folder {
				return errors.New("that folder is already listed")
			}
		}
		s["folders"] = append(list, folder)
		return nil
	})
	if err != nil {
		return "", err
	}
	switch n := CountSkills(dir); n {
	case 0:
		return "Added the folder. It has no skills yet.", nil
	case 1:
		return "Added the folder with 1 skill", nil
	default:
		return fmt.Sprintf("Added the folder with %d skills", n), nil
	}
}

// RemoveSkillFolder takes a folder out of the config.
func RemoveSkillFolder(path, folder string) (string, error) {
	folder = strings.TrimSpace(folder)
	err := Edit(path, func(d *Doc) error {
		s, err := d.skills()
		if err != nil {
			return err
		}
		list := s["folders"].([]any)
		kept := list[:0:0]
		for _, x := range list {
			if folderOf(x) != folder {
				kept = append(kept, x)
			}
		}
		if len(kept) == len(list) {
			return fmt.Errorf("%s isn't a listed skill folder", folder)
		}
		s["folders"] = kept
		return nil
	})
	if err != nil {
		return "", err
	}
	return "Removed the skill folder", nil
}

// SetSkillEnabled turns a skill on or off by id: a local skill's name, or
// server/name for a server's.
func SetSkillEnabled(path, id string, on bool) (string, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return "", errors.New("name a skill")
	}
	err := Edit(path, func(d *Doc) error {
		s, err := d.skills()
		if err != nil {
			return err
		}
		list := s["disabled"].([]any)
		kept := list[:0:0]
		for _, x := range list {
			if x != id {
				kept = append(kept, x)
			}
		}
		if !on {
			kept = append(kept, id)
		}
		s["disabled"] = kept
		return nil
	})
	if err != nil {
		return "", err
	}
	if on {
		return "Turned on " + id, nil
	}
	return fmt.Sprintf("Turned off %s. Agents no longer see it.", id), nil
}

// SetSkillServed has the hub serve a managed skill over MCP, or stop.
// SetSkillsStore records where managed skills live ("hub" or "npx").
func SetSkillsStore(path, store string) error {
	return Edit(path, func(d *Doc) error {
		s, err := d.skills()
		if err != nil {
			return err
		}
		if store == "hub" {
			delete(s, "store")
		} else {
			s["store"] = store
		}
		return nil
	})
}

func SetSkillServed(path, name string, on bool) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", errors.New("name a skill")
	}
	err := Edit(path, func(d *Doc) error {
		s, err := d.skills()
		if err != nil {
			return err
		}
		list, _ := s["served"].([]any)
		kept := []any{}
		for _, x := range list {
			if x != name {
				kept = append(kept, x)
			}
		}
		if on {
			kept = append(kept, name)
		}
		s["served"] = kept
		return nil
	})
	if err != nil {
		return "", err
	}
	if on {
		return fmt.Sprintf("The hub serves %s to every agent", name), nil
	}
	return fmt.Sprintf("The hub no longer serves %s", name), nil
}

// CountSkills counts the skill folders (with a SKILL.md) in dir.
func CountSkills(dir string) int {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	n := 0
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") {
			continue
		}
		if fi, err := os.Stat(filepath.Join(dir, e.Name(), "SKILL.md")); err == nil && !fi.IsDir() {
			n++
		}
	}
	return n
}

// SplitCommand splits a command line into words as a POSIX shell would,
// for quotes and backslashes only (no variables, globs or operators).
func SplitCommand(line string) ([]string, error) {
	var words []string
	var word strings.Builder
	inWord := false
	rs := []rune(strings.TrimSpace(line))
	for i := 0; i < len(rs); i++ {
		c := rs[i]
		switch {
		case c == '\'':
			inWord = true
			i++
			for ; i < len(rs) && rs[i] != '\''; i++ {
				word.WriteRune(rs[i])
			}
			if i >= len(rs) {
				return nil, errors.New("a quote isn't closed")
			}
		case c == '"':
			inWord = true
			i++
			for ; i < len(rs) && rs[i] != '"'; i++ {
				if rs[i] == '\\' && i+1 < len(rs) {
					switch rs[i+1] {
					case '"', '\\', '$', '`':
						i++
					}
				}
				word.WriteRune(rs[i])
			}
			if i >= len(rs) {
				return nil, errors.New("a quote isn't closed")
			}
		case c == '\\':
			inWord = true
			if i+1 < len(rs) {
				i++
				word.WriteRune(rs[i])
			}
		case c == ' ' || c == '\t' || c == '\n':
			if inWord {
				words = append(words, word.String())
				word.Reset()
				inWord = false
			}
		default:
			inWord = true
			word.WriteRune(c)
		}
	}
	if inWord {
		words = append(words, word.String())
	}
	return words, nil
}
