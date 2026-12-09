package render

import (
	"reflect"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/bmjdotnet/teamster/internal/display"
)

const evil = "ab\x1b]0;pwn\x07cd\x1b[2J\u009bef\x90gh\xffij\nkl\tmn"

func controlFree(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	return strings.IndexFunc(s, func(r rune) bool { return unicode.IsControl(r) || r == utf8.RuneError }) < 0
}

func evilRec() Record {
	var r Record
	v := reflect.ValueOf(&r).Elem()
	for i := 0; i < v.NumField(); i++ {
		if v.Field(i).Kind() == reflect.String {
			v.Field(i).SetString(evil)
		}
	}
	r.Tag = "READ"
	return r
}

func TestSanitizeRecordEveryStringField(t *testing.T) {
	r := SanitizeRecord(evilRec())
	v := reflect.ValueOf(r)
	for i := 0; i < v.NumField(); i++ {
		if v.Field(i).Kind() == reflect.String && !controlFree(v.Field(i).String()) {
			t.Errorf("%s not clean: %q", v.Type().Field(i).Name, v.Field(i).String())
		}
	}
	if r.Display != "abcd[2Jefghij kl mn" && !strings.Contains(r.Display, "ij kl mn") {
		t.Errorf("newline/tab must become spaces: %q", r.Display)
	}
	if SanitizeRecord(r).Display != r.Display {
		t.Error("not idempotent")
	}
}

func TestSanitizeRecordCleansNestedUsage(t *testing.T) {
	r := evilRec()
	r.Usage = map[string]interface{}{
		"k" + evil: "v" + evil,
		"nested": map[string]interface{}{
			"a" + evil: []interface{}{"s" + evil, 3.0, map[string]interface{}{"deep" + evil: "x" + evil}},
		},
		"n": 1.5,
	}
	// a hostile, very deep structure must be bounded, not recursed into forever
	deep := map[string]interface{}{"leaf": evil}
	for i := 0; i < 1000; i++ {
		deep = map[string]interface{}{"d": deep}
	}
	r.Usage["deep"] = deep
	got := SanitizeRecord(r).Usage
	var walk func(v interface{})
	walk = func(v interface{}) {
		switch x := v.(type) {
		case string:
			if !controlFree(x) {
				t.Errorf("dirty string %q", x)
			}
		case map[string]interface{}:
			for k, e := range x {
				if !controlFree(k) {
					t.Errorf("dirty key %q", k)
				}
				walk(e)
			}
		case []interface{}:
			for _, e := range x {
				walk(e)
			}
		}
	}
	walk(got)
	if got["n"] != 1.5 {
		t.Errorf("numbers must pass through: %v", got["n"])
	}
	n := got["nested"].(map[string]interface{})
	if len(n) != 1 {
		t.Fatalf("nested lost: %v", n)
	}
	if _, ok := got["deep"]; !ok {
		t.Log("over-deep value dropped at its root, fine")
	}
}

func TestFormatLineSanitisesButKeepsItsOwnColour(t *testing.T) {
	r := evilRec()
	r.Session, r.SessionFull, r.SessionRoot = "s1", "s1", "s1"
	lines := FormatLine(r, nil, 10, 10, func(string) string { return "" })
	if len(lines) == 0 {
		t.Fatal("no output")
	}
	for _, l := range lines {
		if !controlFree(display.StripANSI(l)) {
			t.Errorf("control character reached the output: %q", l)
		}
	}
	if !strings.Contains(strings.Join(lines, ""), "\x1b[") {
		t.Error("feed's own colouring must survive")
	}
}

func FuzzSanitizeRecord(f *testing.F) {
	f.Add("read x", "@a", "s")
	f.Add(evil, evil, evil)
	f.Add("世界", "\x90\x9b", "\xff")
	f.Fuzz(func(t *testing.T, display_, agent, session string) {
		r := SanitizeRecord(Record{Tag: "READ", Display: display_, AgentName: agent, Session: session, SessionFull: session,
			Usage: map[string]interface{}{agent: []interface{}{display_}}})
		for _, s := range []string{r.Display, r.AgentName, r.Session, r.SessionFull} {
			if !controlFree(s) {
				t.Fatalf("dirty %q", s)
			}
		}
		for _, l := range FormatLine(r, nil, 8, 8, func(string) string { return "" }) {
			if !controlFree(display.StripANSI(l)) {
				t.Fatalf("dirty output %q", l)
			}
		}
	})
}
