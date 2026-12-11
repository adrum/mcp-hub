//go:build !windows

package e2e

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

// fakeOAuth is a remote MCP server behind OAuth, with its authorization
// server: protected-resource and authorization-server metadata, dynamic
// registration, an authorize endpoint that approves at once, and a token
// endpoint with PKCE and refresh.
type fakeOAuth struct {
	base string

	mu         sync.Mutex
	redirects  []string
	challenge  string
	valid      string
	issued     int
	registered int
	refreshes  int
	// cimd: the authorization server takes client ID metadata documents,
	// served at /client.json.
	cimd       bool
	cimdClient string
}

func (f *fakeOAuth) handler(t *testing.T) http.Handler {
	mux := http.NewServeMux()
	j := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(v)
	}
	mux.HandleFunc("/.well-known/oauth-protected-resource/mcp", func(w http.ResponseWriter, r *http.Request) {
		j(w, map[string]any{"resource": f.base + "/mcp", "authorization_servers": []string{f.base + "/as"}, "scopes_supported": []string{"mcp"}})
	})
	mux.HandleFunc("/.well-known/oauth-authorization-server/as", func(w http.ResponseWriter, r *http.Request) {
		j(w, map[string]any{"issuer": f.base + "/as", "authorization_endpoint": f.base + "/as/authorize", "token_endpoint": f.base + "/as/token",
			"registration_endpoint": f.base + "/as/register", "code_challenge_methods_supported": []string{"S256"},
			"client_id_metadata_document_supported": f.cimd})
	})
	mux.HandleFunc("/client.json", func(w http.ResponseWriter, r *http.Request) {
		j(w, map[string]any{"client_id": f.base + "/client.json", "client_name": "MCP Hub", "redirect_uris": []string{"http://127.0.0.1/callback"}, "token_endpoint_auth_method": "none"})
	})
	mux.HandleFunc("/as/register", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			RedirectURIs []string `json:"redirect_uris"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		f.mu.Lock()
		f.redirects = req.RedirectURIs
		f.registered++
		f.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		j(w, map[string]any{"client_id": "client-1"})
	})
	mux.HandleFunc("/as/authorize", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if f.cimd {
			// The client id is the document's URL; its redirect matches but
			// for the loopback port (RFC 8252).
			var doc struct {
				ClientID     string   `json:"client_id"`
				RedirectURIs []string `json:"redirect_uris"`
			}
			res, err := http.Get(q.Get("client_id"))
			if err == nil {
				json.NewDecoder(res.Body).Decode(&doc)
				res.Body.Close()
			}
			u, _ := url.Parse(q.Get("redirect_uri"))
			if doc.ClientID != q.Get("client_id") || u == nil || len(doc.RedirectURIs) == 0 || doc.RedirectURIs[0] != "http://"+u.Hostname()+u.Path {
				http.Error(w, "bad client metadata document", http.StatusBadRequest)
				return
			}
			f.mu.Lock()
			f.cimdClient = q.Get("client_id")
			f.challenge = q.Get("code_challenge")
			f.mu.Unlock()
			http.Redirect(w, r, q.Get("redirect_uri")+"?code=code-1&state="+url.QueryEscape(q.Get("state"))+"&iss="+url.QueryEscape(f.base+"/as"), http.StatusFound)
			return
		}
		f.mu.Lock()
		ok := q.Get("client_id") == "client-1" && len(f.redirects) == 1 && q.Get("redirect_uri") == f.redirects[0] &&
			q.Get("resource") == f.base+"/mcp" && q.Get("code_challenge_method") == "S256" && q.Get("scope") == "mcp"
		f.challenge = q.Get("code_challenge")
		f.mu.Unlock()
		if !ok {
			http.Error(w, "bad authorize request: "+r.URL.RawQuery, http.StatusBadRequest)
			return
		}
		http.Redirect(w, r, q.Get("redirect_uri")+"?code=code-1&state="+url.QueryEscape(q.Get("state"))+"&iss="+url.QueryEscape(f.base+"/as"), http.StatusFound)
	})
	mux.HandleFunc("/as/token", func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		f.mu.Lock()
		defer f.mu.Unlock()
		switch r.Form.Get("grant_type") {
		case "authorization_code":
			sum := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
			if r.Form.Get("code") != "code-1" || base64.RawURLEncoding.EncodeToString(sum[:]) != f.challenge || r.Form.Get("resource") != f.base+"/mcp" {
				w.WriteHeader(http.StatusBadRequest)
				j(w, map[string]any{"error": "invalid_grant"})
				return
			}
		case "refresh_token":
			if r.Form.Get("refresh_token") != "refresh-1" {
				w.WriteHeader(http.StatusBadRequest)
				j(w, map[string]any{"error": "invalid_grant"})
				return
			}
			f.refreshes++
		}
		f.issued++
		f.valid = fmt.Sprintf("tok-%d", f.issued)
		j(w, map[string]any{"access_token": f.valid, "token_type": "Bearer", "expires_in": 3600, "refresh_token": "refresh-1"})
	})
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		ok := f.valid != "" && r.Header.Get("Authorization") == "Bearer "+f.valid
		f.mu.Unlock()
		if !ok {
			w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+f.base+`/.well-known/oauth-protected-resource/mcp", scope="mcp"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		b, _ := io.ReadAll(r.Body)
		var msg map[string]any
		json.Unmarshal(b, &msg)
		id, hasID := msg["id"]
		if !hasID {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		reply := func(result any) { j(w, map[string]any{"jsonrpc": "2.0", "id": id, "result": result}) }
		switch msg["method"] {
		case "initialize":
			reply(map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]any{"name": "secure", "version": "1"}})
		case "tools/list":
			reply(map[string]any{"tools": []any{map[string]any{"name": "whoami", "inputSchema": map[string]any{"type": "object"}}}})
		case "tools/call":
			reply(map[string]any{"content": []any{map[string]any{"type": "text", "text": strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")}}})
		default:
			j(w, map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": -32601, "message": "not found"}})
		}
	})
	return mux
}

// A remote server behind OAuth: until the hub signs in, calls say to sign
// in (and the server isn't restarted over and over); `servers login` runs
// discovery, registration and PKCE in the "browser" and keeps the tokens;
// a refused token is renewed; logout forgets the sign-in.
func TestOAuthSignIn(t *testing.T) {
	f := &fakeOAuth{}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	f.base = srv.URL
	e := newEnv(t)
	e.writeConfig(map[string]any{"name": "secure", "url": srv.URL + "/mcp"})
	e.startDaemon()
	s := e.shim()
	s.initialize()

	r := s.call("secure_whoami", map[string]any{})
	if !isError(r) || !strings.Contains(fmt.Sprint(r), "sign") {
		t.Fatalf("before signing in: %v", r)
	}
	st := e.serverState("secure")
	if st["auth"] != "needs-sign-in" || st["state"] != "failed" {
		t.Fatalf("state before signing in: %v", st)
	}

	if r := e.cli("servers", "login", "secure"); r["exitError"] != nil {
		t.Fatalf("login: %v", r)
	}
	// Signing in connects at once: the app shows it signed in, tools known.
	waitFor(t, "the server to connect after the sign-in", func() bool {
		st := e.serverState("secure")
		return st["auth"] == "signed-in" && st["tools"] != nil
	})
	if got := text(t, s.call("secure_whoami", map[string]any{})); got != "tok-1" {
		t.Fatalf("after signing in: %s", got)
	}
	if st := e.serverState("secure"); st["auth"] != "signed-in" {
		t.Fatalf("state after signing in: %v", st)
	}

	// The server stops taking the token: the hub renews it and carries on.
	f.mu.Lock()
	f.valid = "revoked"
	f.mu.Unlock()
	if got := text(t, s.call("secure_whoami", map[string]any{})); got != "tok-2" {
		t.Fatalf("after renewal: %s", got)
	}

	// Signing in again reuses the registration.
	if r := e.cli("servers", "login", "secure"); r["exitError"] != nil {
		t.Fatal(r)
	}
	f.mu.Lock()
	registered := f.registered
	f.mu.Unlock()
	if registered != 1 {
		t.Fatalf("registered %d times", registered)
	}

	// Logout: the next start needs a sign-in again.
	if r := e.cli("servers", "logout", "secure"); r["exitError"] != nil {
		t.Fatal(r)
	}
	f.mu.Lock()
	f.valid = "nobody"
	f.mu.Unlock()
	if r := s.call("secure_whoami", map[string]any{}); !isError(r) {
		t.Fatalf("after logout: %v", r)
	}
	if r := e.cli("servers", "login", "nothing"); r["error"] == nil {
		t.Fatal("logged in to a server that isn't there")
	}
}

// With a client ID metadata document URL set and an authorization server
// that takes them, the URL is the client id and nothing is registered.
func TestOAuthClientMetadataDocument(t *testing.T) {
	f := &fakeOAuth{cimd: true}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	f.base = srv.URL
	e := newEnv(t)
	e.extra = []string{"MCP_HUB_OAUTH_CLIENT_URL=" + srv.URL + "/client.json"}
	e.writeConfig(map[string]any{"name": "secure", "url": srv.URL + "/mcp"})
	if r := e.cli("servers", "login", "secure"); r["exitError"] != nil {
		t.Fatalf("login: %v", r)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.registered != 0 || f.cimdClient != srv.URL+"/client.json" {
		t.Fatalf("registered %d times; client %q", f.registered, f.cimdClient)
	}
}
