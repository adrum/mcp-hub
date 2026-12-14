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
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"github.com/adrum/mcp-hub/protocol"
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
	// RedirectURI is the redirect the client was registered with;
	// RedirectPort its loopback port, when it was MCP Hub's own listener.
	RedirectURI  string `json:"redirectUri,omitempty"`
	RedirectPort int    `json:"redirectPort,omitempty"`
	// ClientName is the name the client registered under; another name
	// configured since means registering again.
	ClientName string `json:"clientName,omitempty"`
}

func (t *Token) clientName() string {
	if t.ClientName == "" {
		return DefaultClient.Name
	}
	return t.ClientName
}

// redirect is the redirect the client was registered with (older
// sign-ins recorded only the loopback port).
func (t *Token) redirect() string {
	if t.RedirectURI != "" {
		return t.RedirectURI
	}
	if t.RedirectPort != 0 {
		return fmt.Sprintf("http://127.0.0.1:%d/callback", t.RedirectPort)
	}
	return ""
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
		"client_name":                DefaultClient.Name,
		"client_uri":                 DefaultClient.URI,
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

// ClientInfo is how the client presents itself when it registers: the
// name and links the consent screen shows. An app embedding MCP Hub
// (Butler) sets its own.
type ClientInfo struct {
	Name    string
	URI     string
	LogoURI string
}

// DefaultClient is MCP Hub's.
var DefaultClient = ClientInfo{Name: protocol.DefaultAppName, URI: "https://austindrummond.com/apps/mcp-hub"}

func (c ClientInfo) orDefault() ClientInfo {
	if c.Name == "" {
		return DefaultClient
	}
	return c
}

// register asks the authorization server for a client id (RFC 7591).
func register(ctx context.Context, md *Metadata, redirect string, client ClientInfo) (id, secret string, err error) {
	if md.RegistrationEndpoint == "" {
		return "", "", fmt.Errorf("%s doesn't let %s register itself; give a client id (--client-id) from an OAuth app you create there, with the redirect URL %s", md.Issuer, client.Name, redirect)
	}
	doc := map[string]any{
		"client_name":                client.Name,
		"redirect_uris":              []string{redirect},
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
		"application_type":           "native",
	}
	if client.URI != "" {
		doc["client_uri"] = client.URI
	}
	if client.LogoURI != "" {
		doc["logo_uri"] = client.LogoURI
	}
	body, _ := json.Marshal(doc)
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
		return "", "", fmt.Errorf("%s refused to register %s: %s", md.Issuer, client.Name, why)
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
	// Redirect receives the authorization server's redirect, for an app
	// that catches it at an address of its own; nil (or one whose
	// Available says false) runs a loopback listener on 127.0.0.1.
	Redirect Redirector
	// Client is how the client presents itself when it registers
	// (DefaultClient when its Name is empty).
	Client ClientInfo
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

	// Where the authorization server sends the browser back: the caller's
	// redirect, or a loopback listener on the port the client was registered
	// with (when there's one and it's free).
	client := o.Client.orDefault()
	red := o.Redirect
	if a, ok := red.(interface{ Available() bool }); ok && !a.Available() {
		red = nil // the app's address can't take it right now
	}
	loopbackUsed := red == nil
	if red == nil {
		port := 0
		if p := o.Previous; p != nil && p.Issuer == md.Issuer && o.ClientID == "" {
			port = p.RedirectPort
		}
		lb, err := newLoopback(port, client.Name)
		if err != nil {
			return nil, err
		}
		defer lb.close()
		red = lb
	}
	redirect := red.URL()

	clientID, secret := o.ClientID, o.ClientSecret
	if clientID == "" {
		// Credentials belong to the authorization server that issued them,
		// and the redirect they were registered with.
		switch {
		case md.ClientMetadataDocuments && ClientMetadataURL != "" && loopbackUsed && client == DefaultClient:
			// The document lists the loopback redirects only.
			clientID = ClientMetadataURL
		case o.Previous != nil && o.Previous.Issuer == md.Issuer && o.Previous.redirect() == redirect && o.Previous.clientName() == client.Name &&
			o.Previous.ClientID != "" && o.Previous.ClientID != ClientMetadataURL:
			clientID, secret = o.Previous.ClientID, o.Previous.ClientSecret
		default:
			if clientID, secret, err = register(ctx, md, redirect, client); err != nil {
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

	if err := o.Open(authURL); err != nil {
		return nil, fmt.Errorf("can't open the browser (%v); open this to sign in: %s", err, authURL)
	}
	wctx, cancel := context.WithTimeout(ctx, o.Timeout)
	defer cancel()
	v, err := red.Wait(wctx, state)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			return nil, errors.New("the sign-in wasn't finished in time")
		}
		return nil, err
	}
	code, err := checkCallback(v, state, md.Issuer)
	if err != nil {
		return nil, err
	}
	t := &Token{Resource: md.Resource, Issuer: md.Issuer, TokenEndpoint: md.TokenEndpoint, ClientID: clientID, ClientSecret: secret, RedirectURI: redirect, ClientName: client.Name}
	if lb, ok := red.(*loopback); ok {
		t.RedirectPort = lb.port
	}
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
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
