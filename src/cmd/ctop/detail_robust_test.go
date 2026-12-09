package main

import (
	"encoding/json"
	"math"
	"reflect"
	"strings"
	"testing"
	"unicode"

	"github.com/muesli/termenv"
)

func hasControl(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) && r != '\n' {
			return true
		}
	}
	return false
}

func TestHumanTokTotal(t *testing.T) {
	for _, n := range []int64{math.MinInt64, math.MinInt64 + 1, -1, -1500, -999_500, math.MaxInt64, math.MaxInt64 - 1} {
		_ = humanTok(n) // must return, not recurse
	}
	if got := humanTok(-1500); got != "-1.5k" {
		t.Errorf("humanTok(-1500) = %q", got)
	}
	if got := humanTok(math.MinInt64); got != "<-999T" {
		t.Errorf("humanTok(MinInt64) = %q", got)
	}
}

func TestHostileNumbersDoNotCrash(t *testing.T) {
	s := leadSnapshot()
	s.StatuslineJSON = strp(`{"input_tokens":1e19,"output_tokens":1e300,"cache_read_input_tokens":9.3e18,"x":-1e19}`)
	s.ToolCallCountsJSON = strp(`{"a":1e19,"b":1e300,"c":9.3e18,"d":9.3e18,"e":-1e19}`)
	s.CompositionJSON = strp(`{"text_pct":-5,"tool_use_pct":1e300,"thinking_pct":2,"reading_pct":-1e9}`)
	s.ContextBreakdown = json.RawMessage(`{"source":"engine","window":-5,"categories":[
{"name":"a","tokens":9223372036854775807,"kind":"used","children":[{"name":"c","tokens":-9223372036854775808}]},
{"name":"b","tokens":-9223372036854775808,"kind":"used"},{"name":"free","tokens":9223372036854775807,"kind":"free"},
{"name":"buf","tokens":9223372036854775807,"kind":"buffer"}]}`)
	s.ContextWindowTokens, s.ContextTokensUsed, s.ContextTokensFree = math.MaxInt64, math.MinInt64, math.MinInt64
	for _, w := range []int{1, 21, 40, 80, 120, 300} {
		for _, p := range []termenv.Profile{termenv.Ascii, termenv.TrueColor} {
			res := renderDetail(inputFor(s), w, 40, fixtureCtx(p))
			for _, l := range res.lines {
				if dw(l) != w {
					t.Fatalf("w=%d: line %d cells %q", w, dw(l), l)
				}
			}
		}
	}
}

// TestEveryStringFieldIsSanitised sets an ESC/OSC payload in each string field
// the pane can receive and checks nothing reaches the output.
func TestEveryStringFieldIsSanitised(t *testing.T) {
	const evil = "ab\x1b]0;pwn\x07cd\x1b[2J\u009bef"
	var set func(v reflect.Value)
	set = func(v reflect.Value) {
		switch v.Kind() {
		case reflect.String:
			if v.CanSet() {
				v.SetString(evil)
			}
		case reflect.Ptr:
			if v.Type().Elem().Kind() == reflect.String {
				p := evil
				v.Set(reflect.ValueOf(&p))
			}
		case reflect.Struct:
			for i := 0; i < v.NumField(); i++ {
				set(v.Field(i))
			}
		}
	}
	s := leadSnapshot()
	set(reflect.ValueOf(s).Elem())
	// JSON-carrying fields must stay parseable; the evil strings go inside.
	s.ToolCallCountsJSON = strp(`{"to` + "\x1b]0;x\x07" + `ol":3}`)
	s.StatuslineJSON = strp(`{"ke` + "\x1b[31m" + `y":3,"status":"st` + "\x1b]0;z\x07" + `"}`)
	s.CompositionJSON = strp(`{"text_pct":0.5}`)
	s.ContextBreakdown = json.RawMessage(`{"source":"en` + "\x1b" + `gine","categories":[{"name":"n` + "\x1b]0;q\x07" + `","tokens":1}]}`)
	row := s.Agent
	for _, in := range []detailInput{
		{row: &row, rosterID: evil, snap: s, snapErr: nil},
		{row: &row, rosterID: "", snap: nil},
		{row: &row, rosterID: evil, snap: nil, snapErr: errString("boom" + evil)},
	} {
		for _, p := range []termenv.Profile{termenv.Ascii, termenv.TrueColor} {
			res := renderDetail(in, 120, 40, fixtureCtx(p))
			for _, l := range res.lines {
				// colour output legitimately carries SGR escapes; strip those
				// and then nothing control may remain.
				if hasControl(stripANSIForTest(l)) {
					t.Fatalf("control character reached the output (%v): %q", p, l)
				}
			}
		}
	}
	// The decode-boundary sanitiser covers the same identity fields.
	a := Agent{SessionID: evil, Relationship: evil, AgentID: evil, Username: evil, RosterID: strp(evil), ParentRef: strp(evil)}
	a.sanitize()
	for _, v := range []string{a.SessionID, a.Relationship, a.AgentID, a.Username, *a.RosterID, *a.ParentRef} {
		if hasControl(v) {
			t.Errorf("Agent.sanitize left a control character in %q", v)
		}
	}
}

type errString string

func (e errString) Error() string { return string(e) }

func TestWideCharactersKeepExactWidth(t *testing.T) {
	s := leadSnapshot()
	s.AgentName = "@世界🌍チーム"
	s.TeamName = "チーム世界🌍"
	s.Model = "模型🌍"
	s.CurrentFocus = "焦点🌍 " + strings.Repeat("世", 60)
	s.ToolCallCountsJSON = strp(`{"ツール世界🌍":9,"mcp__サーバー__ツール名前🌍長い":4,"Read":2}`)
	s.ContextBreakdown = json.RawMessage(`{"source":"engine","window":1000,"categories":[
{"name":"カテゴリ世界🌍長い名前の例","tokens":600,"kind":"used","children":[{"name":"子供🌍世界","tokens":300}]},
{"name":"free","tokens":400,"kind":"free"}]}`)
	for _, w := range []int{21, 40, 80, 120, 160} {
		for _, p := range []termenv.Profile{termenv.Ascii, termenv.TrueColor} {
			res := renderDetail(inputFor(s), w, 40, fixtureCtx(p))
			for i, l := range res.lines {
				if dw(l) != w {
					t.Fatalf("w=%d profile=%v line %d is %d cells: %q", w, p, i, dw(l), stripANSIForTest(l))
				}
			}
		}
	}
	// A wide name is clipped by cells, never by runes.
	if got := ellipsize("世界世界世界", 5); dw(got) > 5 || !strings.HasSuffix(got, "…") {
		t.Errorf("ellipsize = %q (%d cells)", got, dw(got))
	}
}

func TestTinyWidthsStayExact(t *testing.T) {
	for _, w := range []int{1, 2, 3, 5, 8, 21} {
		for _, p := range []termenv.Profile{termenv.Ascii, termenv.TrueColor} {
			res := renderDetail(inputFor(leadSnapshot()), w, 12, fixtureCtx(p))
			if len(res.lines) != 12 {
				t.Fatalf("w=%d: %d lines", w, len(res.lines))
			}
			for i, l := range res.lines {
				if dw(l) != w {
					t.Fatalf("w=%d profile=%v line %d is %d cells: %q", w, p, i, dw(l), l)
				}
			}
		}
	}
}

func FuzzRenderDetail(f *testing.F) {
	f.Add(leadEngineJSON, manyToolsJSON, `{"input_tokens":6,"status":"x"}`, `{"text_pct":0.5}`, "sess", 100, 30, 0)
	f.Add(teammateTranscriptJSON, `{"Read":1}`, `{"output_tokens":1e19}`, `not json`, "s\x1b[2J", 80, 12, 5)
	f.Add(`{"source":"engine","categories":[{"name":"世界","tokens":-9223372036854775808,"children":[{"name":"x","tokens":1}]}]}`,
		`{"":1e300,"b":-1}`, `{"a":9.3e18}`, `{"text_pct":1e300,"tool_use_pct":-3}`, "世界🌍", 1, 1, 1<<20)
	f.Add(`[]`, `[]`, `[]`, `[]`, "", 400, 80, -3)
	f.Fuzz(func(t *testing.T, breakdown, tools, statusline, comp, session string, w, h, scroll int) {
		w = w%300 + 1
		if w < 1 {
			w = -w + 1
		}
		h = h % 80
		if h < 0 {
			h = -h
		}
		s := leadSnapshot()
		s.ContextBreakdown = json.RawMessage(breakdown)
		s.ToolCallCountsJSON = &tools
		s.StatuslineJSON = &statusline
		s.CompositionJSON = &comp
		s.SessionID = session
		ctx := fixtureCtx(termenv.Ascii)
		ctx.scroll = scroll
		res := renderDetail(inputFor(s), w, h, ctx)
		if len(res.lines) != h {
			t.Fatalf("%d lines want %d", len(res.lines), h)
		}
		for i, l := range res.lines {
			if dw(l) != w {
				t.Fatalf("line %d is %d cells want %d: %q", i, dw(l), w, l)
			}
			if hasControl(l) {
				t.Fatalf("control character in line %d: %q", i, l)
			}
		}
	})
}

func TestInvalidUTF8IsStripped(t *testing.T) {
	for _, in := range []string{"a\x90b", "x\x9by", "\xff\xfe", "ok\xc3"} {
		if got := stripControl(in); !strings.EqualFold(got, strings.ToValidUTF8(got, "")) || strings.ContainsAny(got, "\x90\x9b\xff\xfe\xc3") {
			t.Errorf("stripControl(%q) = %q", in, got)
		}
	}
	if got := stripControl("plain 世界"); got != "plain 世界" {
		t.Errorf("valid text changed: %q", got)
	}
}
