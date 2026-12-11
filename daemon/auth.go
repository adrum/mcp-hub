package daemon

import (
	"context"
	"path/filepath"
	"time"

	"github.com/adrum/mcp-hub/oauth"
)

// Remote servers that need OAuth: the hub sends the token from the
// server's sign-in (made with `mcp-hub servers login`, kept in the
// Keychain), renews it when it expires or is refused, and marks the server
// as needing a sign-in when that fails, without restarting it over and
// over.

// Sign-in states in ServerState.Auth.
const (
	AuthSignedIn = "signed-in"
	AuthNeeded   = "needs-sign-in"
)

// tokens is where sign-ins are kept.
func (h *Hub) tokens() oauth.Store {
	if h.opts.Tokens != nil {
		return h.opts.Tokens
	}
	return oauth.DefaultStore(filepath.Join(filepath.Dir(h.opts.Layout.CacheDir), "oauth"))
}

// bearer is the server's access token, renewed first when it has expired
// or (force) was refused, unless someone renewed it since.
func (s *Server) bearer(force bool, used string) (string, error) {
	s.authMu.Lock()
	defer s.authMu.Unlock()
	url := s.Spec().URL
	store := s.hub.tokens()
	t, err := store.Get(url)
	if err != nil || t == nil {
		return "", err
	}
	if force && used != "" && t.AccessToken != used {
		return t.AccessToken, nil
	}
	if force || t.Expired() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := t.Refresh(ctx); err != nil {
			return "", err
		}
		if err := store.Put(url, t); err != nil {
			logf("[%s] %v", s.Name, err)
		}
		logf("[%s] renewed its sign-in", s.Name)
	}
	return t.AccessToken, nil
}

func (s *Server) setSignedIn(ok bool, why string) {
	if s.parent != nil {
		// The configured server shows how its instances' sign-in goes.
		s.parent.setSignedIn(ok, why)
	}
	s.mu.Lock()
	prev := s.auth
	if ok {
		s.auth = AuthSignedIn
	} else {
		s.auth = AuthNeeded
		s.lastError = "needs a sign-in: " + why
	}
	changed := prev != s.auth
	s.mu.Unlock()
	if changed {
		if !ok {
			logf("[%s] needs a sign-in (%s)", s.Name, why)
		}
		s.hub.changedSoon()
	}
}
