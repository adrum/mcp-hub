package skills

// Browsing skills.sh, the open skills directory, through the same public
// endpoints npx skills uses: /api/search (what `npx skills find` calls) and
// the per-skill audits. The rest of skills.sh's API (the leaderboard, the
// curated list) needs a Vercel OIDC token, which a desktop client doesn't
// have. skills.sh rate-limits its public API per IP and encourages caching,
// so callers should search on demand, not poll.

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/austindrummond/mcp-hub/protocol"
)

// RegistryURL is skills.sh, or MCP_HUB_SKILLS_API (for tests).
func RegistryURL() string {
	if u := strings.TrimRight(os.Getenv("MCP_HUB_SKILLS_API"), "/"); u != "" {
		return u
	}
	return "https://skills.sh"
}

// UserAgent is sent with registry requests.
var UserAgent = "mcp-hub"

var httpClient = &http.Client{Timeout: 15 * time.Second}

var ownerRE = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,38})$`)

func getJSON(path string, query url.Values, out any) (int, error) {
	u := RegistryURL() + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequest("GET", u, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("User-Agent", UserAgent)
	req.Header.Set("Accept", "application/json")
	res, err := httpClient.Do(req)
	if err != nil {
		return 0, fmt.Errorf("can't reach skills.sh: %v", err)
	}
	defer res.Body.Close()
	switch {
	case res.StatusCode == http.StatusTooManyRequests:
		return res.StatusCode, errors.New("skills.sh is rate-limiting this Mac; try again in a minute")
	case res.StatusCode != http.StatusOK:
		return res.StatusCode, fmt.Errorf("skills.sh answered HTTP %d", res.StatusCode)
	}
	if err := json.NewDecoder(res.Body).Decode(out); err != nil {
		return res.StatusCode, fmt.Errorf("skills.sh sent something unexpected: %v", err)
	}
	return res.StatusCode, nil
}

type searchHit struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	SkillID  string `json:"skillId"`
	Source   string `json:"source"`
	Installs int64  `json:"installs"`
}

// clean drops control characters from text a remote service sent.
func clean(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
}

func searchOnce(q, owner string) ([]searchHit, error) {
	v := url.Values{"q": {q}}
	if owner != "" {
		v.Set("owner", owner)
	}
	var out struct {
		Skills []searchHit `json:"skills"`
	}
	if _, err := getJSON("/api/search", v, &out); err != nil {
		return nil, err
	}
	for i := range out.Skills {
		h := &out.Skills[i]
		h.ID, h.Name, h.SkillID, h.Source = clean(h.ID), clean(h.Name), clean(h.SkillID), clean(h.Source)
	}
	return out.Skills, nil
}

// Ranking, as npx skills does it: the search wants every word to match, so
// when a multi-word query finds few skills, retry with each word dropped and
// add those partial matches after the exact ones.
const (
	minExact     = 10
	maxFallback  = 6
	maxMerged    = 25
	defaultLimit = 25
)

// Search finds skills on skills.sh. owner limits it to one GitHub owner's
// repositories. installed marks skills already installed (by name).
func Search(query, owner string, limit int, installed func(name string) bool) (*protocol.SkillsFound, error) {
	query = strings.TrimSpace(query)
	if len([]rune(query)) < 2 {
		return nil, errors.New("search for at least 2 characters")
	}
	owner = strings.ToLower(strings.TrimSpace(owner))
	if owner != "" && !ownerRE.MatchString(owner) {
		return nil, fmt.Errorf("%q isn't a GitHub owner", owner)
	}
	if limit <= 0 {
		limit = defaultLimit
	}
	exact, err := searchOnce(query, owner)
	if err != nil {
		return nil, err
	}
	hits := exact
	exactCount := len(exact)
	terms := uniqueFields(query)
	if len(exact) < minExact && len(terms) >= 2 && len(terms) <= maxFallback {
		type cand struct {
			hit        searchHit
			hits, rank int
		}
		seen := map[string]bool{}
		for _, h := range exact {
			seen[h.ID] = true
		}
		cands := map[string]*cand{}
		for i := range terms {
			var rest []string
			for j, t := range terms {
				if j != i {
					rest = append(rest, t)
				}
			}
			list, err := searchOnce(strings.Join(rest, " "), owner)
			if err != nil {
				continue
			}
			for rank, h := range list {
				if seen[h.ID] {
					continue
				}
				if c := cands[h.ID]; c != nil {
					c.hits++
					c.rank = min(c.rank, rank)
				} else {
					cands[h.ID] = &cand{h, 1, rank}
				}
			}
		}
		var partial []*cand
		for _, c := range cands {
			partial = append(partial, c)
		}
		sort.Slice(partial, func(a, b int) bool {
			pa, pb := partial[a], partial[b]
			if pa.hits != pb.hits {
				return pa.hits > pb.hits
			}
			if pa.rank != pb.rank {
				return pa.rank < pb.rank
			}
			return pa.hit.Installs > pb.hit.Installs
		})
		for _, c := range partial {
			if len(hits) >= maxMerged {
				break
			}
			hits = append(hits, c.hit)
		}
	}
	out := &protocol.SkillsFound{Query: query, Skills: []protocol.RegistrySkill{}}
	for i, h := range hits {
		if i >= limit {
			break
		}
		skillID := h.SkillID
		if skillID == "" {
			skillID = h.ID[strings.LastIndex(h.ID, "/")+1:]
		}
		source := h.Source
		if source == "" {
			source = strings.TrimSuffix(h.ID, "/"+skillID)
		}
		r := protocol.RegistrySkill{
			ID: h.ID, Name: h.Name, SkillID: skillID, Source: source, Installs: h.Installs,
			URL: "https://skills.sh/" + h.ID, Match: "partial",
		}
		if r.Name == "" {
			r.Name = skillID
		}
		if i < exactCount {
			r.Match = "exact"
		}
		if installed != nil {
			r.Installed = installed(skillID)
		}
		out.Skills = append(out.Skills, r)
	}
	return out, nil
}

func uniqueFields(s string) []string {
	var out []string
	seen := map[string]bool{}
	for _, f := range strings.Fields(s) {
		if !seen[f] {
			seen[f] = true
			out = append(out, f)
		}
	}
	return out
}

var registryIDRE = regexp.MustCompile(`^[A-Za-z0-9._-]+(/[A-Za-z0-9._-]+){1,2}$`)

func hasDotSegment(id string) bool {
	for _, seg := range strings.Split(id, "/") {
		if seg == "." || seg == ".." {
			return true
		}
	}
	return false
}

// Audits are the partners' security audits of a skill on skills.sh, by
// its id ({source}/{skill}). A skill nobody has audited yet has none.
func Audits(id string) (*protocol.SkillAudits, error) {
	id = strings.Trim(strings.TrimSpace(id), "/")
	if !registryIDRE.MatchString(id) || hasDotSegment(id) {
		return nil, fmt.Errorf("%q isn't a skills.sh id (owner/repo/skill)", id)
	}
	var out struct {
		Audits []protocol.SkillAudit `json:"audits"`
	}
	code, err := getJSON("/api/v1/skills/audit/"+id, nil, &out)
	if code == http.StatusNotFound {
		return &protocol.SkillAudits{ID: id, Audits: []protocol.SkillAudit{}}, nil
	}
	if err != nil {
		return nil, err
	}
	for i := range out.Audits {
		a := &out.Audits[i]
		a.Provider, a.Status, a.RiskLevel, a.Summary = clean(a.Provider), clean(a.Status), clean(a.RiskLevel), clean(a.Summary)
	}
	if out.Audits == nil {
		out.Audits = []protocol.SkillAudit{}
	}
	return &protocol.SkillAudits{ID: id, Audits: out.Audits}, nil
}
