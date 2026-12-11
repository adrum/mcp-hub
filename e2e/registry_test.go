//go:build !windows

package e2e

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

// fakeRegistry stands in for skills.sh's public search and audit endpoints.
func fakeRegistry(t *testing.T) (*httptest.Server, *[]string) {
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/search":
			q := r.URL.Query().Get("q")
			queries = append(queries, q+"|"+r.URL.Query().Get("owner"))
			if q == "slow" {
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			all := []map[string]any{
				{"id": "acme/skills/react-native", "skillId": "react-native", "name": "react-native", "source": "acme/skills", "installs": 1200},
				{"id": "acme/skills/react-web", "skillId": "react-web", "name": "react-web", "source": "acme/skills", "installs": 5000},
				{"id": "other/kit/native-tools", "skillId": "native-tools", "name": "native-tools", "source": "other/kit", "installs": 90},
			}
			var hits []map[string]any
			for _, s := range all {
				ok := true
				for _, word := range strings.Fields(q) {
					ok = ok && strings.Contains(s["name"].(string), word)
				}
				if ok {
					hits = append(hits, s)
				}
			}
			json.NewEncoder(w).Encode(map[string]any{"query": q, "skills": hits})
		case r.URL.Path == "/api/v1/skills/audit/acme/skills/react-native":
			json.NewEncoder(w).Encode(map[string]any{"id": "acme/skills/react-native", "audits": []any{
				map[string]any{"provider": "Socket", "status": "pass", "summary": "No alerts"},
				map[string]any{"provider": "Snyk", "status": "warn", "riskLevel": "MEDIUM", "summary": "1 issue"},
			}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &queries
}

func TestSkillsFindAndAuditUseSkillsSh(t *testing.T) {
	e := newEnv(t)
	srv, queries := fakeRegistry(t)
	t.Setenv("MCP_HUB_SKILLS_API", srv.URL) // newEnv's environ keeps it
	writeSkill(t, filepath.Join(e.userHome(), ".agents/skills/react-web"), "react-web", "Mine.", "")

	// Every word matches: one exact query.
	found := e.cli("skills", "find", "react")
	if got := names(found["skills"]); len(got) != 2 {
		t.Fatal(found)
	}
	for _, s := range found["skills"].([]any) {
		m := s.(map[string]any)
		if m["match"] != "exact" || (m["skillId"] == "react-web") != (m["installed"] == true) {
			t.Fatal(m)
		}
		if m["source"] != "acme/skills" || !strings.HasPrefix(m["url"].(string), "https://skills.sh/acme/skills/") {
			t.Fatal(m)
		}
	}
	// Few exact hits: each word dropped in turn, partial matches after.
	found = e.cli("skills", "find", "react", "native", "--owner", "Acme")
	list := found["skills"].([]any)
	if len(list) != 3 || dig(list[0], "skillId") != "react-native" || dig(list[0], "match") != "exact" || dig(list[1], "match") != "partial" {
		t.Fatal(found)
	}
	if !strings.Contains(strings.Join(*queries, ","), "react native|acme") {
		t.Fatal(*queries)
	}
	if r := e.cli("skills", "find", "x"); r["error"] == nil {
		t.Fatal(r)
	}
	if r := e.cli("skills", "find", "react", "--owner", "bad owner!"); r["error"] == nil {
		t.Fatal(r)
	}
	if r := e.cli("skills", "find", "slow"); !strings.Contains(r["error"].(string), "rate-limiting") {
		t.Fatal(r)
	}

	audits := e.cli("skills", "audit", "acme/skills/react-native")
	if len(audits["audits"].([]any)) != 2 || dig(audits, "audits", 1, "status") != "warn" {
		t.Fatal(audits)
	}
	// Not audited yet: none, not an error.
	if none := e.cli("skills", "audit", "acme/skills/react-web"); none["exitError"] != nil || len(none["audits"].([]any)) != 0 {
		t.Fatal(none)
	}
	if bad := e.cli("skills", "audit", "../etc/passwd"); bad["error"] == nil {
		t.Fatal(bad)
	}
}
