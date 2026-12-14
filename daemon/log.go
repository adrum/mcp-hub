package daemon

import (
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"
)

var (
	logMu  sync.Mutex
	logOut io.Writer = os.Stderr
	// logName starts the hub's own lines ("mcp-hub: ..."): the embedding
	// app's name when it gives one.
	logName = "mcp-hub"
)

// SetLogName sets what the hub's own log lines start with.
func SetLogName(name string) {
	logMu.Lock()
	defer logMu.Unlock()
	if name != "" {
		logName = name
	}
}

// SetLogOutput sends the hub's log lines to w (stderr by default) and
// returns where they went before.
func SetLogOutput(w io.Writer) io.Writer {
	logMu.Lock()
	defer logMu.Unlock()
	prev := logOut
	logOut = w
	return prev
}

// logf writes one timestamped log line.
func logf(format string, args ...any) {
	logMu.Lock()
	defer logMu.Unlock()
	if rest, ok := strings.CutPrefix(format, "mcp-hub: "); ok {
		format = logName + ": " + rest
	}
	line := fmt.Sprintf("%s %s\n", time.Now().UTC().Format("2006-01-02T15:04:05Z"), fmt.Sprintf(format, args...))
	io.WriteString(logOut, line)
}

func nowSecs() int64 { return time.Now().Unix() }
