package lineage

import (
	"fmt"
	"testing"
)

func chain(m map[string]string) func(string) (string, bool) {
	return func(id string) (string, bool) {
		p, ok := m[id]
		return p, ok
	}
}

// These cases are the shared contract: roster.LineageRoot (hub) and ctop's
// lineageIndex.rootOf both delegate to Root, so pinning it here pins both.
func TestRoot(t *testing.T) {
	long := map[string]string{}
	for i := 0; i < MaxHops+5; i++ {
		long[fmt.Sprintf("n%d", i)] = fmt.Sprintf("n%d", i+1)
	}
	cases := []struct {
		name  string
		start string
		links map[string]string
		want  string
	}{
		{"no parent", "L", map[string]string{}, "L"},
		{"teammate to lead", "T", map[string]string{"T": "L"}, "L"},
		{"multi hop", "B", map[string]string{"B": "A", "A": "L"}, "L"},
		{"broken chain stops at last resolvable", "B", map[string]string{"B": "A"}, "A"},
		{"two cycle returns start", "A", map[string]string{"A": "B", "B": "A"}, "A"},
		{"self cycle returns start", "A", map[string]string{"A": "A"}, "A"},
		{"cap", "n0", long, fmt.Sprintf("n%d", MaxHops)},
	}
	for _, c := range cases {
		if got := Root(c.start, chain(c.links)); got != c.want {
			t.Errorf("%s: Root = %q, want %q", c.name, got, c.want)
		}
	}
}
