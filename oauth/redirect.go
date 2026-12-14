package oauth

import (
	"context"
	"errors"
	"fmt"
	"html"
	"net"
	"net/http"
	"net/url"
	"sync"
)

// Redirector receives the browser's redirect back from the authorization
// server. MCP Hub's own is a loopback listener; an app with an address of
// its own (Butler's http://localhost/_butler/oauth/callback, say) supplies
// one in LoginOptions.Redirect. A Redirector may also have an
// Available() bool method: when it says false (the app can't take the
// redirect right now), Login uses the loopback listener instead.
type Redirector interface {
	// URL is the redirect_uri to register and send.
	URL() string
	// Wait blocks until the redirect carrying state arrives, or ctx ends,
	// and returns its query parameters (code, state, iss, or error and
	// error_description). Login checks them.
	Wait(ctx context.Context, state string) (url.Values, error)
}

// checkCallback reads the code from a redirect's query, or why there's
// none.
func checkCallback(v url.Values, state, issuer string) (string, error) {
	switch {
	case v.Get("state") != state:
		return "", errors.New("the sign-in came back with the wrong state; try again")
	case v.Get("error") != "":
		return "", fmt.Errorf("the sign-in was refused: %s %s", v.Get("error"), v.Get("error_description"))
	case v.Get("iss") != "" && v.Get("iss") != issuer:
		return "", fmt.Errorf("the sign-in came back from %s, not %s", v.Get("iss"), issuer)
	case v.Get("code") == "":
		return "", errors.New("the sign-in came back without a code")
	}
	return v.Get("code"), nil
}

// loopback is MCP Hub's own Redirector: http://127.0.0.1:<port>/callback.
type loopback struct {
	ln   net.Listener
	srv  *http.Server
	port int
	app  string
	got  chan url.Values
	once sync.Once
}

// newLoopback listens on port (any free one when it's 0 or taken); app
// names the app on the page the browser lands on.
func newLoopback(port int, app string) (*loopback, error) {
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		if ln, err = net.Listen("tcp", "127.0.0.1:0"); err != nil {
			return nil, err
		}
	}
	l := &loopback{ln: ln, port: ln.Addr().(*net.TCPAddr).Port, app: app, got: make(chan url.Values, 1)}
	l.srv = &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/callback" {
			http.NotFound(w, r)
			return
		}
		v := r.URL.Query()
		msg := "Signed in. You can close this tab and go back to " + l.app + "."
		if e := v.Get("error"); e != "" {
			msg = "The sign-in was refused: " + e + " " + v.Get("error_description")
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, `<!doctype html><meta charset="utf-8"><title>%s</title><body style="font:15px -apple-system,sans-serif;padding:3em;text-align:center">%s</body>`, html.EscapeString(l.app), html.EscapeString(msg))
		l.once.Do(func() { l.got <- v })
	})}
	go l.srv.Serve(ln)
	return l, nil
}

func (l *loopback) URL() string { return fmt.Sprintf("http://127.0.0.1:%d/callback", l.port) }

func (l *loopback) Wait(ctx context.Context, state string) (url.Values, error) {
	select {
	case v := <-l.got:
		return v, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (l *loopback) close() { l.srv.Close() }
