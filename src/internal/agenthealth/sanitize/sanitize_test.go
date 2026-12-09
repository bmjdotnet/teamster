package sanitize

import (
	"strings"
	"testing"
)

func TestText(t *testing.T) {
	for in, want := range map[string]string{
		"claude-opus-5-5":                  "claude-opus-5-5",
		"naïve ✓ 日本":                       "naïve ✓ 日本",
		"a\x1b]0;PWN3\x07b":                "a]0;PWN3b",
		"x\x00y\x7fz\u0085w\u009bv\ttab\n": "xyzwvtab",
	} {
		if got := Text(in); got != want {
			t.Errorf("Text(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestJSON(t *testing.T) {
	clean := `{"source":"engine","n":1e19,"categories":[{"name":"messages","tokens":5}]}`
	if out, ok := JSON(clean); !ok || out != clean {
		t.Errorf("clean JSON changed or rejected: %q %v", out, ok)
	}
	dirty := `{"model":"m\u001b[31m","k\u0007ey":["a\u009bb",{"deep":"x\u0000y"}],"n":1e19,"url":"a&b<c>"}`
	out, ok := JSON(dirty)
	if !ok || strings.ContainsAny(out, "\x1b\x07\x00\u009b") || strings.Contains(out, `\u001b`) || strings.Contains(out, `\u0007`) {
		t.Fatalf("controls survived: %q", out)
	}
	if !strings.Contains(out, `"n":1e19`) || !strings.Contains(out, `"url":"a&b<c>"`) || !strings.Contains(out, `"key"`) || !strings.Contains(out, `"deep":"xy"`) {
		t.Errorf("content altered beyond the controls: %q", out)
	}
	if out, ok := JSON(`{bad`); ok || out != `{bad` {
		t.Errorf("invalid JSON must come back unchanged, ok=false: %q %v", out, ok)
	}
}

func TestClip_CountsRunes(t *testing.T) {
	name := strings.Repeat("é", 40) // 40 characters, 80 bytes
	if got := Clip(name, 64); got != name {
		t.Errorf("a 40-character non-ASCII name was clipped to %d runes", len([]rune(got)))
	}
	long := strings.Repeat("日", 100)
	got := Clip(long, 64)
	if len([]rune(got)) != 64 || !strings.HasPrefix(long, got) {
		t.Errorf("clip to 64 runes: got %d runes", len([]rune(got)))
	}
	if Clip("abc", 0) != "abc" || Clip("abc", 5) != "abc" || Clip("abcdef", 3) != "abc" {
		t.Errorf("ascii clip wrong")
	}
}
