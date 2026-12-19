//go:build !windows

package e2e

import (
	"os"
	"path/filepath"
	"testing"
)

func TestOfferXcodeTools(t *testing.T) {
	e := newEnv(t)
	bridge := filepath.Join(e.root, "mcpbridge")
	e.extra = []string{"MCP_HUB_XCODE_MCPBRIDGE=" + bridge}
	offered := func() bool { return e.cli("servers")["offerXcodeTools"] == true }

	if offered() {
		t.Fatal("offered without Xcode")
	}
	os.WriteFile(bridge, nil, 0o755)
	if !offered() {
		t.Fatal("not offered")
	}
	e.cli("servers", "add", "apple", "--", "xcrun", "mcpbridge")
	if offered() {
		t.Fatal("offered though a server runs it")
	}
	e.cli("servers", "remove", "apple")
	e.cli("servers", "add", "xcode", "--", "true")
	if offered() {
		t.Fatal("offered though the name is taken")
	}

	// The running hub says the same.
	e.cli("servers", "remove", "xcode")
	e.cli("start")
	if rep := e.cli("servers"); rep["hubRunning"] != true || rep["offerXcodeTools"] != true {
		t.Fatalf("from the hub: %v", rep)
	}
}
