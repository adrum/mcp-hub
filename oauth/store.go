package oauth

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// Store keeps each server's sign-in, by the server's URL.
type Store interface {
	Get(serverURL string) (*Token, error) // nil, nil when there's none
	Put(serverURL string, t *Token) error
	Delete(serverURL string) error
}

// DefaultStore is the Keychain on macOS, else files in dir.
// MCP_HUB_TOKEN_STORE=file forces files (tests, headless use).
func DefaultStore(dir string) Store {
	if runtime.GOOS == "darwin" && os.Getenv("MCP_HUB_TOKEN_STORE") != "file" {
		return Keychain{Service: "MCP Hub OAuth"}
	}
	return Files{Dir: dir}
}

// MARK: Keychain

// Keychain keeps sign-ins in the login keychain as generic passwords, one
// per server URL, through /usr/bin/security. Secrets go to it on stdin,
// never on a command line another process could read.
type Keychain struct{ Service string }

func quote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

func (k Keychain) Get(serverURL string) (*Token, error) {
	out, err := exec.Command("/usr/bin/security", "find-generic-password", "-s", k.Service, "-a", serverURL, "-w").Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 44 { // not found
			return nil, nil
		}
		return nil, fmt.Errorf("can't read the sign-in from the Keychain: %v", err)
	}
	b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(out)))
	if err != nil {
		return nil, nil
	}
	var t Token
	if json.Unmarshal(b, &t) != nil {
		return nil, nil
	}
	return &t, nil
}

func (k Keychain) Put(serverURL string, t *Token) error {
	b, _ := json.Marshal(t)
	cmd := exec.Command("/usr/bin/security", "-i")
	cmd.Stdin = strings.NewReader(fmt.Sprintf("add-generic-password -U -s %s -a %s -l %s -w %s\n",
		quote(k.Service), quote(serverURL), quote("MCP Hub: "+serverURL), quote(base64.StdEncoding.EncodeToString(b))))
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("can't save the sign-in to the Keychain: %v %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (k Keychain) Delete(serverURL string) error {
	err := exec.Command("/usr/bin/security", "delete-generic-password", "-s", k.Service, "-a", serverURL).Run()
	var exit *exec.ExitError
	if err != nil && !(errors.As(err, &exit) && exit.ExitCode() == 44) {
		return fmt.Errorf("can't remove the sign-in from the Keychain: %v", err)
	}
	return nil
}

// MARK: files

// Files keeps sign-ins as private files in Dir.
type Files struct{ Dir string }

func (f Files) path(serverURL string) string {
	sum := sha256.Sum256([]byte(serverURL))
	return filepath.Join(f.Dir, hex.EncodeToString(sum[:8])+".json")
}

func (f Files) Get(serverURL string) (*Token, error) {
	b, err := os.ReadFile(f.path(serverURL))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var t Token
	if json.Unmarshal(b, &t) != nil {
		return nil, nil
	}
	return &t, nil
}

func (f Files) Put(serverURL string, t *Token) error {
	if err := os.MkdirAll(f.Dir, 0o700); err != nil {
		return err
	}
	b, _ := json.Marshal(t)
	tmp := f.path(serverURL) + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, f.path(serverURL))
}

func (f Files) Delete(serverURL string) error {
	err := os.Remove(f.path(serverURL))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
