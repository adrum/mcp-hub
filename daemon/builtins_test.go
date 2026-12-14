package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/adrum/mcp-hub/config"
)

// OnStart hands the embedder the hub; ReloadBuiltins asks BuiltinsFunc
// again and applies what it says.
func TestReloadBuiltinsInProcess(t *testing.T) {
	root, err := os.MkdirTemp("/tmp", "mh")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	l := testLayout(root)
	l.Socket = filepath.Join(root, "s", "hub.sock")
	var calls atomic.Int32
	names := atomic.Value{}
	names.Store([]string{"one"})
	started := make(chan *Hub, 1)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Options{Layout: l, PrimeWait: time.Millisecond,
			BuiltinsFunc: func() []config.Server {
				calls.Add(1)
				var out []config.Server
				for _, n := range names.Load().([]string) {
					out = append(out, config.Server{Name: n, Command: "/usr/bin/true", Args: []string{}, Env: map[string]string{}, Enabled: true, Mode: config.ModeShared, Bundle: "App"})
				}
				return out
			},
			OnStart: func(h *Hub) { started <- h }})
	}()
	var h *Hub
	select {
	case h = <-started:
	case err := <-done:
		t.Fatal(err)
	case <-time.After(10 * time.Second):
		t.Fatal("OnStart wasn't called")
	}
	has := func(n string) bool { return h.server(n) != nil }
	if !has("one") || calls.Load() == 0 {
		t.Fatal("the first built-ins didn't load")
	}
	names.Store([]string{"two"})
	h.ReloadBuiltins()
	if has("one") || !has("two") || h.server("two").Spec().Bundle != "App" {
		t.Fatal("ReloadBuiltins didn't apply the new built-ins")
	}
	cancel()
	<-done
}

// LogToFile sends the hub's lines, named for the app, to Layout.LogFile.
func TestLogToFile(t *testing.T) {
	root, err := os.MkdirTemp("/tmp", "mh")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	l := testLayout(root)
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Options{Layout: l, LogToFile: true, AppName: "Some App", PrimeWait: time.Millisecond, OnStart: func(*Hub) { close(started) }})
	}()
	select {
	case <-started:
	case err := <-done:
		t.Fatal(err)
	case <-time.After(10 * time.Second):
		t.Fatal("the hub didn't start")
	}
	cancel()
	<-done
	b, err := os.ReadFile(l.LogFile)
	if err != nil || !strings.Contains(string(b), "Some App: ") || !strings.Contains(string(b), "listening on") {
		t.Fatalf("log: %v %s", err, b)
	}
	SetLogName("mcp-hub")
}
