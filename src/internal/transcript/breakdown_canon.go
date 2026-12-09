package transcript

import (
	"errors"
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// The reconstruction must agree byte-for-byte with Python's
// json.dumps(x, sort_keys=True, separators=(",", ":"), ensure_ascii=False),
// because Claude Code omits a request blob whenever the message is already an
// ordinary transcript row, and those rows are found by that hash. Go's
// encoding/json differs (HTML escaping, float formatting, map key order), so
// this file carries a small order-preserving parser and a Python-compatible
// canonical encoder. Lengths are Python len(), i.e. Unicode code points.

type jkind uint8

const (
	jNull jkind = iota
	jBool
	jNum
	jStr
	jArr
	jObj
)

type jval struct {
	kind jkind
	b    bool
	s    string // string value, or the raw number literal
	arr  []jval
	obj  []jkv
}

type jkv struct {
	k string
	v jval
}

func (v *jval) get(key string) *jval {
	if v == nil || v.kind != jObj {
		return nil
	}
	for i := range v.obj {
		if v.obj[i].k == key {
			return &v.obj[i].v
		}
	}
	return nil
}

func (v *jval) str() (string, bool) {
	if v == nil || v.kind != jStr {
		return "", false
	}
	return v.s, true
}

func (v *jval) int() (int, bool) {
	if v == nil || v.kind != jNum {
		return 0, false
	}
	if n, err := strconv.ParseInt(v.s, 10, 64); err == nil {
		return int(n), true
	}
	f, err := strconv.ParseFloat(v.s, 64)
	if err != nil || math.IsInf(f, 0) {
		return 0, false
	}
	return int(f), true
}

var errJSON = errors.New("transcript: malformed json")

type jparser struct {
	b []byte
	i int
}

func parseJSON(b []byte) (jval, error) {
	p := jparser{b: b}
	p.ws()
	v, err := p.value(0)
	if err != nil {
		return jval{}, err
	}
	p.ws()
	if p.i != len(p.b) {
		return jval{}, errJSON
	}
	return v, nil
}

func (p *jparser) ws() {
	for p.i < len(p.b) {
		switch p.b[p.i] {
		case ' ', '\t', '\n', '\r':
			p.i++
		default:
			return
		}
	}
}

func (p *jparser) value(depth int) (jval, error) {
	if depth > 512 || p.i >= len(p.b) {
		return jval{}, errJSON
	}
	switch c := p.b[p.i]; {
	case c == '{':
		p.i++
		v := jval{kind: jObj}
		p.ws()
		if p.i < len(p.b) && p.b[p.i] == '}' {
			p.i++
			return v, nil
		}
		for {
			p.ws()
			if p.i >= len(p.b) || p.b[p.i] != '"' {
				return jval{}, errJSON
			}
			k, err := p.str()
			if err != nil {
				return jval{}, err
			}
			p.ws()
			if p.i >= len(p.b) || p.b[p.i] != ':' {
				return jval{}, errJSON
			}
			p.i++
			p.ws()
			e, err := p.value(depth + 1)
			if err != nil {
				return jval{}, err
			}
			dup := false
			for j := range v.obj {
				if v.obj[j].k == k {
					v.obj[j].v = e // Python dict: last value wins, first position kept
					dup = true
					break
				}
			}
			if !dup {
				v.obj = append(v.obj, jkv{k, e})
			}
			p.ws()
			if p.i >= len(p.b) {
				return jval{}, errJSON
			}
			if p.b[p.i] == ',' {
				p.i++
				continue
			}
			if p.b[p.i] == '}' {
				p.i++
				return v, nil
			}
			return jval{}, errJSON
		}
	case c == '[':
		p.i++
		v := jval{kind: jArr}
		p.ws()
		if p.i < len(p.b) && p.b[p.i] == ']' {
			p.i++
			return v, nil
		}
		for {
			p.ws()
			e, err := p.value(depth + 1)
			if err != nil {
				return jval{}, err
			}
			v.arr = append(v.arr, e)
			p.ws()
			if p.i >= len(p.b) {
				return jval{}, errJSON
			}
			if p.b[p.i] == ',' {
				p.i++
				continue
			}
			if p.b[p.i] == ']' {
				p.i++
				return v, nil
			}
			return jval{}, errJSON
		}
	case c == '"':
		s, err := p.str()
		return jval{kind: jStr, s: s}, err
	case c == 't':
		return p.lit("true", jval{kind: jBool, b: true})
	case c == 'f':
		return p.lit("false", jval{kind: jBool})
	case c == 'n':
		return p.lit("null", jval{kind: jNull})
	case c == '-' || (c >= '0' && c <= '9'):
		st := p.i
		if p.b[p.i] == '-' {
			p.i++
		}
		for p.i < len(p.b) {
			c := p.b[p.i]
			if (c >= '0' && c <= '9') || c == '.' || c == 'e' || c == 'E' || c == '+' || c == '-' {
				p.i++
				continue
			}
			break
		}
		lit := string(p.b[st:p.i])
		if _, err := strconv.ParseFloat(lit, 64); err != nil && !errors.Is(err, strconv.ErrRange) {
			return jval{}, errJSON
		}
		return jval{kind: jNum, s: lit}, nil
	}
	return jval{}, errJSON
}

func (p *jparser) lit(word string, v jval) (jval, error) {
	if len(p.b)-p.i < len(word) || string(p.b[p.i:p.i+len(word)]) != word {
		return jval{}, errJSON
	}
	p.i += len(word)
	return v, nil
}

func hexv(c byte) rune {
	switch {
	case c >= '0' && c <= '9':
		return rune(c - '0')
	case c >= 'a' && c <= 'f':
		return rune(c-'a') + 10
	case c >= 'A' && c <= 'F':
		return rune(c-'A') + 10
	}
	return -1
}

func (p *jparser) hex4() (rune, bool) {
	if len(p.b)-p.i < 4 {
		return 0, false
	}
	var r rune
	for k := 0; k < 4; k++ {
		h := hexv(p.b[p.i+k])
		if h < 0 {
			return 0, false
		}
		r = r<<4 | h
	}
	p.i += 4
	return r, true
}

func (p *jparser) str() (string, error) {
	p.i++ // opening quote
	st := p.i
	for p.i < len(p.b) {
		c := p.b[p.i]
		if c == '"' {
			s := string(p.b[st:p.i])
			p.i++
			return s, nil
		}
		if c == '\\' {
			break
		}
		p.i++
	}
	var sb strings.Builder
	sb.Write(p.b[st:p.i])
	for p.i < len(p.b) {
		c := p.b[p.i]
		switch {
		case c == '"':
			p.i++
			return sb.String(), nil
		case c == '\\':
			p.i++
			if p.i >= len(p.b) {
				return "", errJSON
			}
			e := p.b[p.i]
			p.i++
			switch e {
			case '"', '\\', '/':
				sb.WriteByte(e)
			case 'b':
				sb.WriteByte('\b')
			case 'f':
				sb.WriteByte('\f')
			case 'n':
				sb.WriteByte('\n')
			case 'r':
				sb.WriteByte('\r')
			case 't':
				sb.WriteByte('\t')
			case 'u':
				r, ok := p.hex4()
				if !ok {
					return "", errJSON
				}
				if utf16.IsSurrogate(r) {
					if len(p.b)-p.i >= 6 && p.b[p.i] == '\\' && p.b[p.i+1] == 'u' {
						save := p.i
						p.i += 2
						r2, ok := p.hex4()
						if ok {
							if d := utf16.DecodeRune(r, r2); d != utf8.RuneError {
								sb.WriteRune(d)
								continue
							}
						}
						p.i = save
					}
					r = utf8.RuneError // lone surrogate: Python would fail to encode it
				}
				sb.WriteRune(r)
			default:
				return "", errJSON
			}
		default:
			sb.WriteByte(c)
			p.i++
		}
	}
	return "", errJSON
}

// pyNumber renders a JSON number literal the way json.loads then json.dumps does.
func pyNumber(lit string) string {
	if !strings.ContainsAny(lit, ".eE") {
		if strings.TrimLeft(lit, "-0") == "" {
			return "0"
		}
		return lit
	}
	f, _ := strconv.ParseFloat(lit, 64)
	return pyFloatRepr(f)
}

// pyFloatRepr is Python's repr(float) as json.dumps emits it.
func pyFloatRepr(f float64) string {
	switch {
	case math.IsInf(f, 1):
		return "Infinity"
	case math.IsInf(f, -1):
		return "-Infinity"
	case math.IsNaN(f):
		return "NaN"
	case f == 0:
		if math.Signbit(f) {
			return "-0.0"
		}
		return "0.0"
	}
	sign := ""
	if f < 0 {
		sign = "-"
		f = -f
	}
	e := strconv.FormatFloat(f, 'e', -1, 64) // d.ddde±XX
	ei := strings.IndexByte(e, 'e')
	digits := strings.Replace(e[:ei], ".", "", 1)
	exp, _ := strconv.Atoi(e[ei+1:])
	decpt := exp + 1
	switch {
	case decpt > 16 || decpt < -3:
		m := digits[:1]
		if len(digits) > 1 {
			m += "." + digits[1:]
		}
		es := "+"
		if exp < 0 {
			es = "-"
			exp = -exp
		}
		x := strconv.Itoa(exp)
		if len(x) < 2 {
			x = "0" + x
		}
		return sign + m + "e" + es + x
	case decpt <= 0:
		return sign + "0." + strings.Repeat("0", -decpt) + digits
	case decpt >= len(digits):
		return sign + digits + strings.Repeat("0", decpt-len(digits)) + ".0"
	default:
		return sign + digits[:decpt] + "." + digits[decpt:]
	}
}

const hexdigits = "0123456789abcdef"

func appendPyString(dst []byte, s string) []byte {
	dst = append(dst, '"')
	st := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x20 && c != '"' && c != '\\' {
			continue
		}
		dst = append(dst, s[st:i]...)
		switch c {
		case '"':
			dst = append(dst, '\\', '"')
		case '\\':
			dst = append(dst, '\\', '\\')
		case '\n':
			dst = append(dst, '\\', 'n')
		case '\r':
			dst = append(dst, '\\', 'r')
		case '\t':
			dst = append(dst, '\\', 't')
		case '\b':
			dst = append(dst, '\\', 'b')
		case '\f':
			dst = append(dst, '\\', 'f')
		default:
			dst = append(dst, '\\', 'u', '0', '0', hexdigits[c>>4], hexdigits[c&0xf])
		}
		st = i + 1
	}
	dst = append(dst, s[st:]...)
	return append(dst, '"')
}

// appendCanon appends the sort_keys=True compact Python serialization of v.
func appendCanon(dst []byte, v *jval) []byte { return appendCanonFmt(dst, v, pyNumber) }

// appendCanonJS is appendCanon with JavaScript number formatting (see jsNumber).
func appendCanonJS(dst []byte, v *jval) []byte { return appendCanonFmt(dst, v, jsNumber) }

func appendCanonFmt(dst []byte, v *jval, num func(string) string) []byte {
	switch v.kind {
	case jNull:
		return append(dst, "null"...)
	case jBool:
		if v.b {
			return append(dst, "true"...)
		}
		return append(dst, "false"...)
	case jNum:
		return append(dst, num(v.s)...)
	case jStr:
		return appendPyString(dst, v.s)
	case jArr:
		dst = append(dst, '[')
		for i := range v.arr {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst = appendCanonFmt(dst, &v.arr[i], num)
		}
		return append(dst, ']')
	default:
		idx := make([]int, len(v.obj))
		for i := range idx {
			idx[i] = i
		}
		sort.Slice(idx, func(a, b int) bool { return v.obj[idx[a]].k < v.obj[idx[b]].k })
		dst = append(dst, '{')
		for n, i := range idx {
			if n > 0 {
				dst = append(dst, ',')
			}
			dst = appendPyString(dst, v.obj[i].k)
			dst = append(dst, ':')
			dst = appendCanonFmt(dst, &v.obj[i].v, num)
		}
		return append(dst, '}')
	}
}

// jsNumber renders a JSON number literal the way JavaScript's JSON.stringify
// renders the parsed value (Number.prototype.toString). Claude Code computes
// its blob hashes in JS, and JS and Python disagree for |x| < 1e-6 or >= 1e21
// exponents ("1e-7" vs "1e-07"), 1e-6 <= |x| < 1e-4 ("0.00001" vs "1e-05"),
// 1e16 <= |x| < 1e21 ("10000000000000000" vs "1e+16") and whole floats
// ("1" vs "1.0"). Messages holding such a number are indexed under both hashes.
func jsNumber(lit string) string {
	f, err := strconv.ParseFloat(lit, 64)
	if err != nil && !errors.Is(err, strconv.ErrRange) {
		return lit
	}
	if math.IsInf(f, 0) || math.IsNaN(f) {
		return "null"
	}
	if f == 0 {
		return "0"
	}
	sign := ""
	if f < 0 {
		sign, f = "-", -f
	}
	e := strconv.FormatFloat(f, 'e', -1, 64)
	ei := strings.IndexByte(e, 'e')
	digits := strings.Replace(e[:ei], ".", "", 1)
	exp, _ := strconv.Atoi(e[ei+1:])
	k, n := len(digits), exp+1
	switch {
	case k <= n && n <= 21:
		return sign + digits + strings.Repeat("0", n-k)
	case 0 < n && n <= 21:
		return sign + digits[:n] + "." + digits[n:]
	case -6 < n && n <= 0:
		return sign + "0." + strings.Repeat("0", -n) + digits
	}
	m := digits[:1]
	if k > 1 {
		m += "." + digits[1:]
	}
	es := "+"
	if n-1 < 0 {
		es = "-"
	}
	return sign + m + "e" + es + strconv.Itoa(abs(n-1))
}

func abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

// hasJSDiff reports whether v holds a number whose JS and Python renderings differ.
func hasJSDiff(v *jval) bool {
	switch v.kind {
	case jNum:
		return pyNumber(v.s) != jsNumber(v.s)
	case jArr:
		for i := range v.arr {
			if hasJSDiff(&v.arr[i]) {
				return true
			}
		}
	case jObj:
		for i := range v.obj {
			if hasJSDiff(&v.obj[i].v) {
				return true
			}
		}
	}
	return false
}

func pyStringLen(s string) int {
	n := 2
	for i := 0; i < len(s); {
		c := s[i]
		if c < utf8.RuneSelf {
			switch {
			case c == '"' || c == '\\' || c == '\n' || c == '\r' || c == '\t' || c == '\b' || c == '\f':
				n += 2
			case c < 0x20:
				n += 6
			default:
				n++
			}
			i++
			continue
		}
		_, w := utf8.DecodeRuneInString(s[i:])
		i += w
		n++
	}
	return n
}

// canonLen is len(json.dumps(v, ensure_ascii=False, separators=(",", ":"))) in
// code points. It is independent of key order, so it also equals the length of
// the sort_keys form.
func canonLen(v *jval) int {
	switch v.kind {
	case jNull:
		return 4
	case jBool:
		if v.b {
			return 4
		}
		return 5
	case jNum:
		return len(pyNumber(v.s))
	case jStr:
		return pyStringLen(v.s)
	case jArr:
		n := 2
		for i := range v.arr {
			if i > 0 {
				n++
			}
			n += canonLen(&v.arr[i])
		}
		return n
	default:
		n := 2
		for i := range v.obj {
			if i > 0 {
				n++
			}
			n += pyStringLen(v.obj[i].k) + 1 + canonLen(&v.obj[i].v)
		}
		return n
	}
}

// pyL is the prototype's L(): len() of a string, else the compact-dump length.
// A missing value (nil) is the prototype's default "" (or {} where noted by callers).
func pyL(v *jval) int {
	if v == nil {
		return 0
	}
	if v.kind == jStr {
		return utf8.RuneCountInString(v.s)
	}
	return canonLen(v)
}

// pyIsSpace matches Python's str.isspace for lstrip().
func pyIsSpace(r rune) bool {
	switch {
	case r == ' ' || (r >= '\t' && r <= '\r') || (r >= 0x1c && r <= 0x1f):
		return true
	case r == 0x85 || r == 0xa0 || r == 0x1680 || (r >= 0x2000 && r <= 0x200a):
		return true
	case r == 0x2028 || r == 0x2029 || r == 0x202f || r == 0x205f || r == 0x3000:
		return true
	}
	return false
}
