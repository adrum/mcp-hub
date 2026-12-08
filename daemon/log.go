package daemon

import (
	"fmt"
	"io"
	"os"
	"sync"
	"time"
)

var (
	logMu  sync.Mutex
	logOut io.Writer = os.Stderr
)

// SetLogOutput sends the hub's log lines to w (stderr by default).
func SetLogOutput(w io.Writer) {
	logMu.Lock()
	defer logMu.Unlock()
	logOut = w
}

// logf writes one timestamped log line.
func logf(format string, args ...any) {
	line := fmt.Sprintf("%s %s\n", time.Now().UTC().Format("2006-01-02T15:04:05Z"), fmt.Sprintf(format, args...))
	logMu.Lock()
	defer logMu.Unlock()
	io.WriteString(logOut, line)
}

func nowSecs() int64 { return time.Now().Unix() }
