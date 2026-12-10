package daemon

import (
	"fmt"
	"sort"
	"strings"
)

// Tool names the hub exposes: <server>_<tool>, made to fit MCP's
// ^[a-zA-Z0-9_-]{1,64}$.
//
//   - Characters outside [a-zA-Z0-9_-] become _.
//   - A name longer than 64 characters is cut to 55 and given _ plus 8 hex
//     digits of a hash of the server and tool names.
//   - When two pairs end up with the same name (server a_b tool c and
//     server a tool b_c are both a_b_c), pairs are taken in (server, tool)
//     order: the first keeps the plain name, later ones get the hashed
//     form. So names depend only on the set of pairs.

// MaxNameLen is MCP's limit on tool names.
const MaxNameLen = 64

const hashLen = 8

// fnv64 is FNV-1a, 64-bit: stable across builds and platforms.
func fnv64(b []byte) uint64 {
	h := uint64(0xcbf29ce484222325)
	for _, c := range b {
		h ^= uint64(c)
		h *= 0x100000001b3
	}
	return h
}

// Sanitize maps characters outside [a-zA-Z0-9_-] to _; empty becomes _.
func Sanitize(s string) string {
	var b strings.Builder
	for _, c := range s {
		if c < 128 && (isAlnum(byte(c)) || c == '_' || c == '-') {
			b.WriteRune(c)
		} else {
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "_"
	}
	return b.String()
}

func isAlnum(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

func hashed(base, key string) string {
	keep := MaxNameLen - hashLen - 1
	if len(base) > keep {
		base = base[:keep]
	}
	return fmt.Sprintf("%s_%08x", base, uint32(fnv64([]byte(key))))
}

// toolPair is a server's tool (or prompt). bare: the server is
// Unprefixed, so the name is the tool's own.
type toolPair struct {
	server, tool string
	bare         bool
}

// assignNames gives each (server, tool) pair its exposed name, in order.
func assignNames(pairs []toolPair) []string {
	order := make([]int, len(pairs))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool {
		pa, pb := pairs[order[a]], pairs[order[b]]
		// Unprefixed servers first, so their plain names win a collision.
		if pa.bare != pb.bare {
			return pa.bare
		}
		if pa.server != pb.server {
			return pa.server < pb.server
		}
		return pa.tool < pb.tool
	})
	used := map[string]bool{}
	out := make([]string, len(pairs))
	for _, i := range order {
		p := pairs[i]
		base := Sanitize(p.server) + "_" + Sanitize(p.tool)
		if p.bare {
			base = Sanitize(p.tool)
		}
		key := p.server + "\x00" + p.tool
		name := base
		if len(base) > MaxNameLen {
			name = hashed(base, key)
		}
		if used[name] {
			name = hashed(base, key)
		}
		for n := 1; used[name]; n++ {
			name = hashed(base, fmt.Sprintf("%s\x00%d", key, n))
		}
		used[name] = true
		out[i] = name
	}
	return out
}

// validToolName matches ^[a-zA-Z0-9_-]{1,64}$.
func validToolName(name string) bool {
	if len(name) < 1 || len(name) > MaxNameLen {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if !(isAlnum(c) || c == '_' || c == '-') {
			return false
		}
	}
	return true
}
