// Package oauth signs MCP Hub in to remote MCP servers that need OAuth
// (the MCP authorization spec): it finds the server's authorization server
// through its protected-resource metadata, registers MCP Hub as a client
// (dynamic client registration, or a client id given), runs the
// authorization-code flow with PKCE in the browser against a loopback
// redirect, and keeps the tokens (refreshing them) in a Store, the macOS
// Keychain by default. The hub signs in once per server; every session
// shares the sign-in, as it shares the connection.
package oauth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Token is what a sign-in leaves: the tokens and what's needed to refresh
// them.
type Token struct {
	AccessToken   string `json:"accessToken"`
	RefreshToken  string `json:"refreshToken,omitempty"`
	ExpiresAt     int64  `json:"expiresAt,omitempty"`
	Scope         string `json:"scope,omitempty"`
	Resource      string `json:"resource"`
	Issuer        string `json:"issuer"`
	TokenEndpoint string `json:"tokenEndpoint"`
	ClientID      string `json:"clientId"`
	ClientSecret  string `json:"clientSecret,omitempty"`
	// RedirectPort is the loopback port the client was registered with.
	RedirectPort int `json:"redirectPort,omitempty"`
}

// Expired: no longer usable (or about to stop being).
func (t *Token) Expired() bool {
	return t.ExpiresAt != 0 && time.Now().Add(60*time.Second).Unix() >= t.ExpiresAt
}

// Client is the HTTP client used for every OAuth request.
var Client = &http.Client{Timeout: 30 * time.Second}

// UserAgent is sent on every request.
var UserAgent = "mcp-hub"

// MARK: discovery

// Metadata is what discovery found about a server's authorization.
type Metadata struct {
	Resource              string   `json:"resource"`
	Issuer                string   `json:"issuer"`
	AuthorizationEndpoint string   `json:"authorizationEndpoint"`
	TokenEndpoint         string   `json:"tokenEndpoint"`
	RegistrationEndpoint  string   `json:"registrationEndpoint,omitempty"`
	Scopes                []string `json:"scopes,omitempty"`
	// ClientMetadataDocuments: the authorization server takes a URL as the
	// client id (client ID metadata documents), so no registration.
	ClientMetadataDocuments bool `json:"clientMetadataDocuments,omitempty"`
}

// ClientMetadataURL is where MCP Hub's client ID metadata document is
// served (see ClientMetadata). When it's set and an authorization server
// supports such documents, it's the client id and nothing is registered;
// otherwise MCP Hub registers itself (dynamic client registration).
var ClientMetadataURL = ""

// ClientMetadata is the client ID metadata document to serve at url.
// Loopback redirects may use any port (RFC 8252), so the URIs carry none.
func ClientMetadata(url string) map[string]any {
	return map[string]any{
		"client_id":                  url,
		"client_name":                "MCP Hub",
		"client_uri":                 "https://austindrummond.com/apps/mcp-hub",
		"redirect_uris":              []string{"http://127.0.0.1/callback", "http://localhost/callback"},
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
		"application_type":           "native",
	}
}

var authParam = regexp.MustCompile(`([a-zA-Z_]+)="([^"]*)"`)

// Challenge reads a WWW-Authenticate header's Bearer parameters.
func Challenge(header string) map[string]string {
	out := map[string]string{}
	for _, m := range authParam.FindAllStringSubmatch(header, -1) {
		out[strings.ToLower(m[1])] = m[2]
	}
	return out
}

func getJSON(ctx context.Context, u string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", UserAgent)
	res, err := Client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: HTTP %d", u, res.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(out)
}

// wellKnown is where RFC 8414 and RFC 9728 put metadata for a URL: the
// well-known path inserted before the URL's own path, then at the root.
func wellKnown(raw, name string) []string {
	u, err := url.Parse(raw)
	if err != nil {
		return nil
	}
	origin := u.Scheme + "://" + u.Host
	path := strings.TrimRight(u.EscapedPath(), "/")
	var out []string
	if path != "" {
		out = append(out, origin+"/.well-known/"+name+path)
	}
	return append(out, origin+"/.well-known/"+name)
}

// Probe asks the server what it needs: nil when it answers without a
// sign-in, else the WWW-Authenticate of its 401.
func Probe(ctx context.Context, serverURL string, headers map[string]string) (*string, error) {
	body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"mcp-hub","version":"0"}}}`
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, serverURL, strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("User-Agent", UserAgent)
	res, err := Client.Do(req)
	if err != nil {
		return nil, err
	}
	res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		return nil, nil
	}
	h := res.Header.Get("WWW-Authenticate")
	return &h, nil
}

// Discover finds the authorization server for serverURL, from its 401's
// WWW-Authenticate when there is one. A server with no protected-resource
// metadata is taken to be its own authorization server (MCP 2025-03-26).
func Discover(ctx context.Context, serverURL, wwwAuthenticate string) (*Metadata, error) {
	ch := Challenge(wwwAuthenticate)
	var prm struct {
		Resource             string   `json:"resource"`
		AuthorizationServers []string `json:"authorization_servers"`
		ScopesSupported      []string `json:"scopes_supported"`
	}
	candidates := wellKnown(serverURL, "oauth-protected-resource")
	if rm := ch["resource_metadata"]; rm != "" {
		candidates = append([]string{rm}, candidates...)
	}
	found := false
	for _, u := range candidates {
		if getJSON(ctx, u, &prm) == nil && len(prm.AuthorizationServers) > 0 {
			found = true
			break
		}
	}
	md := &Metadata{Resource: serverURL}
	issuer := ""
	if found {
		issuer = prm.AuthorizationServers[0]
		if prm.Resource != "" {
			md.Resource = prm.Resource
		}
		md.Scopes = prm.ScopesSupported
	} else {
		u, err := url.Parse(serverURL)
		if err != nil {
			return nil, err
		}
		issuer = u.Scheme + "://" + u.Host
	}
	if s := ch["scope"]; s != "" {
		md.Scopes = strings.Fields(s)
	}
	var as struct {
		Issuer                string   `json:"issuer"`
		AuthorizationEndpoint string   `json:"authorization_endpoint"`
		TokenEndpoint         string   `json:"token_endpoint"`
		RegistrationEndpoint  string   `json:"registration_endpoint"`
		CodeChallengeMethods  []string `json:"code_challenge_methods_supported"`
		CIMD                  bool     `json:"client_id_metadata_document_supported"`
	}
	asFound := false
	for _, u := range append(wellKnown(issuer, "oauth-authorization-server"), wellKnown(issuer, "openid-configuration")...) {
		if getJSON(ctx, u, &as) == nil && as.AuthorizationEndpoint != "" && as.TokenEndpoint != "" {
			asFound = true
			break
		}
	}
	switch {
	case asFound:
		md.Issuer, md.AuthorizationEndpoint, md.TokenEndpoint, md.RegistrationEndpoint = as.Issuer, as.AuthorizationEndpoint, as.TokenEndpoint, as.RegistrationEndpoint
		md.ClientMetadataDocuments = as.CIMD
		if md.Issuer == "" {
			md.Issuer = issuer
		}
		if len(as.CodeChallengeMethods) > 0 && !contains(as.CodeChallengeMethods, "S256") {
			return nil, fmt.Errorf("%s doesn't support PKCE with S256, which MCP requires", issuer)
		}
	case !found:
		// The 2025-03-26 defaults, for servers with no metadata at all.
		md.Issuer = issuer
		md.AuthorizationEndpoint, md.TokenEndpoint, md.RegistrationEndpoint = issuer+"/authorize", issuer+"/token", issuer+"/register"
	default:
		return nil, fmt.Errorf("couldn't read the metadata of %s, the authorization server %s names", issuer, serverURL)
	}
	return md, nil
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

// MARK: registration

// register asks the authorization server for a client id (RFC 7591).
func register(ctx context.Context, md *Metadata, redirect string) (id, secret string, err error) {
	if md.RegistrationEndpoint == "" {
		return "", "", fmt.Errorf("%s doesn't let MCP Hub register itself; give a client id (--client-id) from an OAuth app you create there, with the redirect URL %s", md.Issuer, redirect)
	}
	body, _ := json.Marshal(map[string]any{
		"client_name":                "MCP Hub",
		"redirect_uris":              []string{redirect},
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
		"application_type":           "native",
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, md.RegistrationEndpoint, strings.NewReader(string(body)))
	if err != nil {
		return "", "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", UserAgent)
	res, err := Client.Do(req)
	if err != nil {
		return "", "", err
	}
	defer res.Body.Close()
	var out struct {
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
		Error        string `json:"error"`
		Description  string `json:"error_description"`
	}
	json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&out)
	if res.StatusCode >= 300 || out.ClientID == "" {
		why := out.Description
		if why == "" {
			why = out.Error
		}
		if why == "" {
			why = fmt.Sprintf("HTTP %d", res.StatusCode)
		}
		return "", "", fmt.Errorf("%s refused to register MCP Hub: %s", md.Issuer, why)
	}
	return out.ClientID, out.ClientSecret, nil
}

// MARK: sign-in

// LoginOptions say how to sign in.
type LoginOptions struct {
	// Headers go on the probe (an API key the server also wants, say).
	Headers map[string]string
	// ClientID and ClientSecret, when the server doesn't allow
	// registration.
	ClientID, ClientSecret string
	// Previous is the server's last sign-in: its client is reused.
	Previous *Token
	// Open shows the authorization URL to the user (the browser by
	// default).
	Open func(authURL string) error
	// Timeout for the user to finish in the browser (default 5 minutes).
	Timeout time.Duration
}

// ErrNotNeeded: the server answered without a sign-in.
var ErrNotNeeded = errors.New("it doesn't ask for a sign-in")

func randomString(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// OpenBrowser opens a URL with macOS's open (or xdg-open).
func OpenBrowser(u string) error {
	if path, err := exec.LookPath("open"); err == nil {
		return exec.Command(path, u).Run()
	}
	return exec.Command("xdg-open", u).Run()
}

// Login runs the whole flow for serverURL and returns the new tokens.
func Login(ctx context.Context, serverURL string, o LoginOptions) (*Token, error) {
	challenge, err := Probe(ctx, serverURL, o.Headers)
	if err != nil {
		return nil, fmt.Errorf("can't reach %s: %v", serverURL, err)
	}
	if challenge == nil {
		return nil, ErrNotNeeded
	}
	md, err := Discover(ctx, serverURL, *challenge)
	if err != nil {
		return nil, err
	}
	if o.Open == nil {
		o.Open = OpenBrowser
	}
	if o.Timeout == 0 {
		o.Timeout = 5 * time.Minute
	}

	// The loopback redirect: the port the client was registered with, when
	// there's one and it's free.
	port := 0
	if p := o.Previous; p != nil && p.Issuer == md.Issuer && o.ClientID == "" {
		port = p.RedirectPort
	}
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		ln, err = net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return nil, err
		}
	}
	defer ln.Close()
	actual := ln.Addr().(*net.TCPAddr).Port
	redirect := fmt.Sprintf("http://127.0.0.1:%d/callback", actual)

	clientID, secret := o.ClientID, o.ClientSecret
	if clientID == "" {
		// Credentials belong to the authorization server that issued them,
		// and the redirect they were registered with.
		switch {
		case md.ClientMetadataDocuments && ClientMetadataURL != "":
			clientID = ClientMetadataURL
		case o.Previous != nil && o.Previous.Issuer == md.Issuer && o.Previous.RedirectPort == actual && o.Previous.ClientID != "" && o.Previous.ClientID != ClientMetadataURL:
			clientID, secret = o.Previous.ClientID, o.Previous.ClientSecret
		default:
			if clientID, secret, err = register(ctx, md, redirect); err != nil {
				return nil, err
			}
		}
	}

	verifier := randomString(32)
	sum := sha256.Sum256([]byte(verifier))
	state := randomString(16)
	q := url.Values{}
	q.Set("response_type", "code")
	q.Set("client_id", clientID)
	q.Set("redirect_uri", redirect)
	q.Set("code_challenge", base64.RawURLEncoding.EncodeToString(sum[:]))
	q.Set("code_challenge_method", "S256")
	q.Set("state", state)
	q.Set("resource", md.Resource)
	if len(md.Scopes) > 0 {
		q.Set("scope", strings.Join(md.Scopes, " "))
	}
	sep := "?"
	if strings.Contains(md.AuthorizationEndpoint, "?") {
		sep = "&"
	}
	authURL := md.AuthorizationEndpoint + sep + q.Encode()

	type result struct {
		code string
		err  error
	}
	got := make(chan result, 1)
	var once sync.Once
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/callback" {
			http.NotFound(w, r)
			return
		}
		v := r.URL.Query()
		res := result{code: v.Get("code")}
		switch {
		case v.Get("state") != state:
			res.err = errors.New("the sign-in came back with the wrong state; try again")
		case v.Get("error") != "":
			res.err = fmt.Errorf("the sign-in was refused: %s %s", v.Get("error"), v.Get("error_description"))
		case v.Get("iss") != "" && v.Get("iss") != md.Issuer:
			res.err = fmt.Errorf("the sign-in came back from %s, not %s", v.Get("iss"), md.Issuer)
		case res.code == "":
			res.err = errors.New("the sign-in came back without a code")
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		msg := "Signed in. You can close this tab and go back to MCP Hub."
		if res.err != nil {
			msg = res.err.Error()
		}
		fmt.Fprintf(w, `<!doctype html><meta charset="utf-8"><title>MCP Hub</title><body style="font:15px -apple-system,sans-serif;padding:3em;text-align:center">%s</body>`, html.EscapeString(msg))
		once.Do(func() { got <- res })
	})}
	go srv.Serve(ln)
	defer srv.Close()

	if err := o.Open(authURL); err != nil {
		return nil, fmt.Errorf("can't open the browser (%v); open this to sign in: %s", err, authURL)
	}
	var res result
	select {
	case res = <-got:
	case <-time.After(o.Timeout):
		return nil, errors.New("the sign-in wasn't finished in time")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if res.err != nil {
		return nil, res.err
	}
	t := &Token{Resource: md.Resource, Issuer: md.Issuer, TokenEndpoint: md.TokenEndpoint, ClientID: clientID, ClientSecret: secret, RedirectPort: actual}
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", res.code)
	form.Set("redirect_uri", redirect)
	form.Set("code_verifier", verifier)
	if err := t.exchange(ctx, form); err != nil {
		return nil, err
	}
	return t, nil
}

// Refresh trades the refresh token for new tokens.
func (t *Token) Refresh(ctx context.Context) error {
	if t.RefreshToken == "" {
		return errors.New("the sign-in can't be renewed; sign in again")
	}
	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", t.RefreshToken)
	return t.exchange(ctx, form)
}

func (t *Token) exchange(ctx context.Context, form url.Values) error {
	form.Set("client_id", t.ClientID)
	form.Set("resource", t.Resource)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.TokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", UserAgent)
	if t.ClientSecret != "" {
		req.SetBasicAuth(url.QueryEscape(t.ClientID), url.QueryEscape(t.ClientSecret))
	}
	res, err := Client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	var out struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
		Scope        string `json:"scope"`
		Error        string `json:"error"`
		Description  string `json:"error_description"`
	}
	json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&out)
	if res.StatusCode >= 300 || out.AccessToken == "" {
		why := out.Description
		if why == "" {
			why = out.Error
		}
		if why == "" {
			why = fmt.Sprintf("HTTP %d", res.StatusCode)
		}
		return fmt.Errorf("%s didn't give a token: %s", t.Issuer, why)
	}
	t.AccessToken = out.AccessToken
	if out.RefreshToken != "" {
		t.RefreshToken = out.RefreshToken
	}
	t.ExpiresAt = 0
	if out.ExpiresIn > 0 {
		t.ExpiresAt = time.Now().Unix() + out.ExpiresIn
	}
	if out.Scope != "" {
		t.Scope = out.Scope
	}
	return nil
}
