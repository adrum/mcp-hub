package oauth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

// fixedRedirect is an app's own callback: the test's "browser" hands it
// the redirect's query.
type fixedRedirect struct {
	uri string
	got chan url.Values
}

func (f *fixedRedirect) URL() string { return f.uri }
func (f *fixedRedirect) Wait(ctx context.Context, state string) (url.Values, error) {
	select {
	case v := <-f.got:
		return v, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// fakeAS is a protected MCP endpoint and its authorization server; refuse
// makes authorize send an error back.
func fakeAS(t *testing.T, refuse bool) (*httptest.Server, *[]string) {
	var registered []string
	mux := http.NewServeMux()
	var base string
	j := func(w http.ResponseWriter, v any) { json.NewEncoder(w).Encode(v) }
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+base+`/prm"`)
		w.WriteHeader(http.StatusUnauthorized)
	})
	mux.HandleFunc("/prm", func(w http.ResponseWriter, r *http.Request) {
		j(w, map[string]any{"resource": base + "/mcp", "authorization_servers": []string{base}})
	})
	mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
		j(w, map[string]any{"issuer": base, "authorization_endpoint": base + "/authorize", "token_endpoint": base + "/token", "registration_endpoint": base + "/register"})
	})
	mux.HandleFunc("/register", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			RedirectURIs []string `json:"redirect_uris"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		registered = append(registered, req.RedirectURIs...)
		j(w, map[string]any{"client_id": "c1"})
	})
	mux.HandleFunc("/authorize", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if refuse {
			http.Redirect(w, r, q.Get("redirect_uri")+"?error=access_denied&error_description=no&state="+q.Get("state"), http.StatusFound)
			return
		}
		http.Redirect(w, r, q.Get("redirect_uri")+"?code=k&state="+q.Get("state")+"&iss="+url.QueryEscape(base), http.StatusFound)
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		if r.Form.Get("redirect_uri") != "http://localhost/_app/oauth/callback" {
			w.WriteHeader(http.StatusBadRequest)
			j(w, map[string]any{"error": "invalid_grant"})
			return
		}
		j(w, map[string]any{"access_token": "tok", "refresh_token": "r", "expires_in": 60})
	})
	srv := httptest.NewServer(mux)
	base = srv.URL
	return srv, &registered
}

// browser follows the authorize URL up to the redirect and hands the
// redirect's query to the app's callback.
func browser(red *fixedRedirect) func(string) error {
	return func(u string) error {
		c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		res, err := c.Get(u)
		if err != nil {
			return err
		}
		res.Body.Close()
		loc, err := url.Parse(res.Header.Get("Location"))
		if err != nil {
			return err
		}
		red.got <- loc.Query()
		return nil
	}
}

// An app's own redirect is registered, sent and used in the token
// exchange; a second sign-in reuses the client registered with it.
func TestLoginWithAnAppsRedirect(t *testing.T) {
	srv, registered := fakeAS(t, false)
	defer srv.Close()
	red := &fixedRedirect{uri: "http://localhost/_app/oauth/callback", got: make(chan url.Values, 1)}
	tok, err := Login(context.Background(), srv.URL+"/mcp", LoginOptions{Redirect: red, Open: browser(red)})
	if err != nil {
		t.Fatal(err)
	}
	if tok.AccessToken != "tok" || tok.RedirectURI != red.uri || tok.RedirectPort != 0 {
		t.Fatalf("token: %+v", tok)
	}
	if len(*registered) != 1 || (*registered)[0] != red.uri {
		t.Fatalf("registered: %v", *registered)
	}
	if _, err := Login(context.Background(), srv.URL+"/mcp", LoginOptions{Redirect: red, Open: browser(red), Previous: tok}); err != nil {
		t.Fatal(err)
	}
	if len(*registered) != 1 {
		t.Fatalf("registered again: %v", *registered)
	}
}

// An error the authorization server sends back is the login's error.
func TestLoginRefusedThroughAnAppsRedirect(t *testing.T) {
	srv, _ := fakeAS(t, true)
	defer srv.Close()
	red := &fixedRedirect{uri: "http://localhost/_app/oauth/callback", got: make(chan url.Values, 1)}
	_, err := Login(context.Background(), srv.URL+"/mcp", LoginOptions{Redirect: red, Open: browser(red)})
	if err == nil || err.Error() != "the sign-in was refused: access_denied no" {
		t.Fatalf("err: %v", err)
	}
}
