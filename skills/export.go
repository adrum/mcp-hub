package skills

// A .skill file is a zip of the skill's folder, as Anthropic's skill
// packager writes it and Claude accepts for upload.

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// IfExists says what Export does when the .skill file is already there.
type IfExists int

const (
	ExistsFail IfExists = iota
	ExistsReplace
	// ExistsNumber keeps both, writing "name 2.skill" and so on.
	ExistsNumber
)

// Export writes the skill folder dir to <outDir>/<name>.skill and returns
// the path written.
func Export(dir, name, outDir string, exist IfExists) (string, error) {
	// A hand-added folder's name needn't pass validName, only be one.
	if name == "" || name == "." || name == ".." || filepath.Base(name) != name {
		return "", fmt.Errorf("%q isn't a skill name", name)
	}
	root, err := filepath.EvalSymlinks(dir) // installed skills are often links
	if err != nil {
		return "", err
	}
	if !exists(filepath.Join(root, "SKILL.md")) {
		return "", fmt.Errorf("no SKILL.md in %s", dir)
	}
	dest, err := filepath.Abs(filepath.Join(outDir, name+".skill"))
	if err != nil {
		return "", err
	}
	// Inside the skill, the zip would pack itself.
	out, err := filepath.EvalSymlinks(filepath.Dir(dest))
	if err != nil {
		return "", err
	}
	if within(root, out) {
		return "", fmt.Errorf("can't write %s inside the skill's own folder; pick another with --output", name+".skill")
	}
	if exist == ExistsFail && exists(dest) {
		return "", fmt.Errorf("%s already exists", dest)
	}
	tmp, err := os.CreateTemp(filepath.Dir(dest), ".skill-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	z := zip.NewWriter(tmp)
	manifest := false
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch {
			case rel == ".":
				return nil
			case d.Name() == ".git", d.Name() == "node_modules", d.Name() == "__pycache__", rel == "evals":
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() == ".DS_Store" || strings.HasSuffix(d.Name(), ".pyc") {
			return nil
		}
		// A link to a file of the skill's own is packed as that file; one
		// that reaches outside is left out.
		if d.Type()&fs.ModeSymlink != 0 {
			t, err := filepath.EvalSymlinks(p)
			if err != nil || !within(root, t) {
				return nil
			}
		}
		info, err := os.Stat(p)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		manifest = manifest || rel == "SKILL.md"
		h, err := zip.FileInfoHeader(info)
		if err != nil {
			return err
		}
		h.Name, h.Method = name+"/"+filepath.ToSlash(rel), zip.Deflate
		w, err := z.CreateHeader(h)
		if err != nil {
			return err
		}
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.Copy(w, f)
		return err
	})
	if err != nil {
		return "", err
	}
	if !manifest {
		return "", fmt.Errorf("%s's SKILL.md links outside its folder", name)
	}
	if err := z.Close(); err != nil {
		return "", err
	}
	if err := tmp.Chmod(0o644); err != nil {
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if exist == ExistsReplace {
		return dest, os.Rename(tmp.Name(), dest)
	}
	return claim(tmp.Name(), dest, exist == ExistsNumber)
}

// claim gives tmp the name dest without replacing anything, even a file
// another export wrote meanwhile; with number, the next free name.
func claim(tmp, dest string, number bool) (string, error) {
	base := strings.TrimSuffix(dest, ".skill")
	for i := 2; ; i++ {
		err := os.Link(tmp, dest)
		switch {
		case err == nil:
			return dest, nil
		case errors.Is(err, fs.ErrExist) && number:
			dest = fmt.Sprintf("%s %d.skill", base, i)
		case errors.Is(err, fs.ErrExist):
			return "", fmt.Errorf("%s already exists", dest)
		case !exists(dest):
			return dest, os.Rename(tmp, dest) // a volume without hard links
		default:
			return "", err
		}
	}
}

// within says whether p is dir or inside it; both resolved.
func within(dir, p string) bool {
	rel, err := filepath.Rel(dir, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
