package transcript

import (
	"bytes"
	"encoding/binary"
	"math"
	"regexp"
	"strconv"
	"strings"
)

// Images and documents are estimated in TOKENS, the way the API bills them,
// not as characters: a base64 image's length says nothing about its token
// cost (a 2000x1506 JPEG is 575k base64 chars but ~3.9k tokens), and feeding
// it through the chars/token ratio broke the per-agent calibration.
//
// Source: https://platform.claude.com/docs/en/build-with-claude/vision
// ("Resolution and token cost") and .../vision-coordinates ("How Claude
// resizes and pads images", reference implementation), fetched 2026-11-23:
//   - cost = ceil(w/28) * ceil(h/28) visual tokens (28x28 patches);
//   - an image is first resized to the largest aspect-preserving size whose
//     padded edges stay <= max edge and whose cost stays <= max tokens;
//   - tiers: high-resolution (Claude 4.7 and later) 2576 px / 4784 tokens,
//     standard (all other models) 1568 px / 1568 tokens.
// PDFs (.../pdf-support): each page costs its extracted text (1,500-3,000
// tokens, content-dependent) plus a page image of at most 1,568 tokens.

const (
	imagePatch        = 28
	stdMaxEdge        = 1568
	stdMaxTokens      = 1568
	highMaxEdge       = 2576
	highMaxTokens     = 4784
	pdfTokensPerPage  = stdMaxTokens + 2250 // page image cap + midpoint of the 1,500-3,000 text range
	imageHeaderBudget = 256 << 10           // decoded bytes scanned for dimensions
	pdfDecodeBudget   = 32 << 20            // decoded bytes scanned for page objects
)

// ImageTokens is the documented visual-token cost of a w x h image on the
// given tier, after the API's resize-to-fit.
func ImageTokens(w, h int, highRes bool) int {
	edge, budget := stdMaxEdge, stdMaxTokens
	if highRes {
		edge, budget = highMaxEdge, highMaxTokens
	}
	rw, rh := resizedSize(w, h, edge, budget)
	return patches(rw) * patches(rh)
}

func patches(n int) int { return (n + imagePatch - 1) / imagePatch }

// resizedSize ports the docs' reference implementation exactly (binary search
// on the long edge, Python round() = round-half-even).
func resizedSize(w, h, maxEdge, maxTokens int) (int, int) {
	fits := func(w, h int) bool {
		return patches(w)*imagePatch <= maxEdge && patches(h)*imagePatch <= maxEdge && patches(w)*patches(h) <= maxTokens
	}
	if w <= 0 || h <= 0 || fits(w, h) {
		return w, h
	}
	if h > w {
		rh, rw := resizedSize(h, w, maxEdge, maxTokens)
		return rw, rh
	}
	aspect := float64(w) / float64(h)
	other := func(long int) int { return max(int(math.RoundToEven(float64(long)/aspect)), 1) }
	lo, hi := 1, w
	for lo+1 < hi {
		mid := (lo + hi) / 2
		if fits(mid, other(mid)) {
			lo = mid
		} else {
			hi = mid
		}
	}
	return lo, other(lo)
}

// highResModel reports whether model is on the high-resolution vision tier
// (Claude 4.7 and later). The family/version is parsed wherever "claude-"
// appears, so provider ids parse too (Bedrock "us.anthropic.claude-opus-4-1-
// 20250805-v1:0", Vertex "claude-opus-4-5@20251101"). An id with no parseable
// version gets the standard tier: the cheaper estimate, and a wrong guess
// there costs at most the high tier's extra tokens on that image.
func highResModel(model string) bool {
	i := strings.Index(model, "claude-")
	if i < 0 {
		return false
	}
	rest := model[i+len("claude-"):]
	if at := strings.IndexByte(rest, '@'); at >= 0 {
		rest = rest[:at]
	}
	major, minor := -1, 0
	for _, part := range strings.Split(rest, "-") {
		n, ok := leadingInt(part)
		if !ok || len(part) >= 8 { // skip family names and date suffixes
			if major >= 0 {
				break
			}
			continue
		}
		if major < 0 {
			major = n
			continue
		}
		minor = n
		break
	}
	if major < 0 {
		return false
	}
	return major > 4 || (major == 4 && minor >= 7)
}

func leadingInt(s string) (int, bool) {
	end := 0
	for end < len(s) && s[end] >= '0' && s[end] <= '9' {
		end++
	}
	if end == 0 {
		return 0, false
	}
	n, err := strconv.Atoi(s[:end])
	return n, err == nil
}

// addImage adds an image block's token cost for both tiers to out. An image
// whose dimensions cannot be read (URL/file source, unknown format, header
// beyond the scanned prefix) costs the tier's maximum.
func addImage(b *jval, out *counts) {
	w, h, ok := 0, 0, false
	src := b.get("source")
	if t, _ := src.get("type").str(); t == "base64" {
		if data, isStr := src.get("data").str(); isStr {
			w, h, ok = imageDims(decodePrefix(data, imageHeaderBudget))
		}
	}
	if !ok {
		out[slotImgStd] += stdMaxTokens
		out[slotImgHigh] += highMaxTokens
		return
	}
	out[slotImgStd] += ImageTokens(w, h, false)
	out[slotImgHigh] += ImageTokens(w, h, true)
}

var (
	pdfPage  = regexp.MustCompile(`/Type\s*/Page[^s]`)
	pdfCount = regexp.MustCompile(`/Count\s+(\d+)`)
)

const (
	pdfChunk    = 1 << 20
	pdfCarry    = 64
	pdfMaxCount = 10000
)

// pdfPages estimates a PDF's page count from its decoded bytes, streamed in
// 1 MiB chunks (64-byte carry between chunks) up to pdfDecodeBudget:
// max(uncompressed page objects, largest /Count in 1..10000), at least 1.
// /Count catches PDF 1.5+ files whose page objects sit in compressed object
// streams; an outline /Count can only over-, never under-estimate.
func pdfPages(data string) int {
	objs, count := 0, 0
	var carry []byte
	b64Stream(data, pdfDecodeBudget, pdfChunk, func(chunk []byte) {
		buf := append(carry, chunk...)
		for _, m := range pdfPage.FindAllIndex(buf, -1) {
			if m[1] > len(carry) {
				objs++
			}
		}
		for _, m := range pdfCount.FindAllSubmatch(buf, -1) {
			if n, err := strconv.Atoi(string(m[1])); err == nil && n <= pdfMaxCount && n > count {
				count = n
			}
		}
		carry = append(carry[:0:0], buf[max(len(buf)-pdfCarry, 0):]...)
	})
	return max(objs, count, 1)
}

// addDocument adds a base64 PDF document's token estimate (pdfPages x
// pdfTokensPerPage)
// to out and reports true. Other document sources return false and are counted
// as characters by the caller.
func addDocument(b *jval, out *counts) bool {
	src := b.get("source")
	t, _ := src.get("type").str()
	data, isStr := src.get("data").str()
	if t != "base64" || !isStr {
		return false
	}
	out[slotDocTokens] += pdfPages(data) * pdfTokensPerPage
	return true
}

// toolResultChars is the character count of a tool_result's content with its
// image (and base64 document) blocks taken out; those are added to out as
// tokens instead.
func toolResultChars(c *jval, out *counts) int {
	if c == nil || c.kind != jArr {
		return pyL(c)
	}
	n, kept := 2, 0
	for i := range c.arr {
		e := &c.arr[i]
		t, _ := e.get("type").str()
		if t == "image" {
			addImage(e, out)
			continue
		}
		if t == "document" && addDocument(e, out) {
			continue
		}
		if kept > 0 {
			n++
		}
		n += canonLen(e)
		kept++
	}
	return n
}

// b64Stream decodes standard base64 from data, calling fn with decoded chunks
// of at most chunk bytes, until budget bytes. The rule is explicit so the
// Python reference (gen_parity.py b64_stream) matches it on any input:
// '\n', '\r' and ' ' are skipped; complete 4-character quanta are decoded;
// '=' finishes the current quantum (2 chars -> 1 byte, 3 chars -> 2 bytes) and
// stops; any other non-alphabet character stops, keeping what was decoded.
func b64Stream(data string, budget, chunk int, fn func([]byte)) {
	buf := make([]byte, 0, min(chunk, budget)+3)
	var q [4]byte
	nq, total := 0, 0
	flush := func() {
		if len(buf) > 0 {
			fn(buf)
			buf = buf[:0]
		}
	}
	emit := func(bs ...byte) bool {
		for _, c := range bs {
			if total >= budget {
				return false
			}
			buf = append(buf, c)
			total++
			if len(buf) >= chunk {
				flush()
			}
		}
		return true
	}
	for i := 0; i < len(data); i++ {
		c := data[i]
		if c == '\n' || c == '\r' || c == ' ' {
			continue
		}
		v := b64val(c)
		if v < 0 {
			if c == '=' {
				switch nq {
				case 2:
					emit(q[0]<<2 | q[1]>>4)
				case 3:
					emit(q[0]<<2|q[1]>>4, q[1]<<4|q[2]>>2)
				}
			}
			break
		}
		q[nq] = byte(v)
		nq++
		if nq == 4 {
			nq = 0
			if !emit(q[0]<<2|q[1]>>4, q[1]<<4|q[2]>>2, q[2]<<6|q[3]) {
				break
			}
		}
	}
	flush()
}

func b64val(c byte) int {
	switch {
	case c >= 'A' && c <= 'Z':
		return int(c - 'A')
	case c >= 'a' && c <= 'z':
		return int(c-'a') + 26
	case c >= '0' && c <= '9':
		return int(c-'0') + 52
	case c == '+':
		return 62
	case c == '/':
		return 63
	}
	return -1
}

// decodePrefix decodes at most budget bytes of data (b64Stream rules).
func decodePrefix(data string, budget int) []byte {
	var out []byte
	b64Stream(data, budget, budget, func(b []byte) { out = append(out, b...) })
	return out
}

const maxImageDim = 1 << 20

// imageDims reads width and height from a PNG, JPEG, GIF or WebP header.
// A zero or implausibly large (> 1<<20 px) dimension counts as unreadable.
func imageDims(b []byte) (int, int, bool) {
	w, h, ok := rawImageDims(b)
	if !ok || w <= 0 || h <= 0 || w > maxImageDim || h > maxImageDim {
		return 0, 0, false
	}
	return w, h, true
}

func rawImageDims(b []byte) (int, int, bool) {
	switch {
	case len(b) >= 24 && bytes.HasPrefix(b, []byte("\x89PNG\r\n\x1a\n")) && string(b[12:16]) == "IHDR":
		w, h := binary.BigEndian.Uint32(b[16:]), binary.BigEndian.Uint32(b[20:])
		if w > maxImageDim || h > maxImageDim { // before int(): no wrap on 32-bit
			return 0, 0, false
		}
		return int(w), int(h), true
	case len(b) >= 10 && (bytes.HasPrefix(b, []byte("GIF87a")) || bytes.HasPrefix(b, []byte("GIF89a"))):
		return int(binary.LittleEndian.Uint16(b[6:])), int(binary.LittleEndian.Uint16(b[8:])), true
	case len(b) >= 30 && string(b[:4]) == "RIFF" && string(b[8:12]) == "WEBP":
		return webpDims(b)
	case len(b) >= 4 && b[0] == 0xff && b[1] == 0xd8:
		return jpegDims(b)
	}
	return 0, 0, false
}

func webpDims(b []byte) (int, int, bool) {
	switch string(b[12:16]) {
	case "VP8 ":
		if b[23] == 0x9d && b[24] == 0x01 && b[25] == 0x2a {
			return int(binary.LittleEndian.Uint16(b[26:]) & 0x3fff), int(binary.LittleEndian.Uint16(b[28:]) & 0x3fff), true
		}
	case "VP8L":
		if b[20] == 0x2f {
			w := 1 + (int(b[21]) | int(b[22]&0x3f)<<8)
			h := 1 + (int(b[22]>>6) | int(b[23])<<2 | int(b[24]&0x0f)<<10)
			return w, h, true
		}
	case "VP8X":
		w := 1 + (int(b[24]) | int(b[25])<<8 | int(b[26])<<16)
		h := 1 + (int(b[27]) | int(b[28])<<8 | int(b[29])<<16)
		return w, h, true
	}
	return 0, 0, false
}

func jpegDims(b []byte) (int, int, bool) {
	i := 2
	for i+3 < len(b) {
		if b[i] != 0xff {
			i++
			continue
		}
		m := b[i+1]
		switch {
		case m == 0xff:
			i++
			continue
		case m == 0x01 || m == 0xd8 || (m >= 0xd0 && m <= 0xd7):
			i += 2
			continue
		case m == 0xd9 || m == 0xda:
			return 0, 0, false
		}
		seg := int(binary.BigEndian.Uint16(b[i+2:]))
		isSOF := m >= 0xc0 && m <= 0xcf && m != 0xc4 && m != 0xc8 && m != 0xcc
		if isSOF {
			if i+9 > len(b) {
				return 0, 0, false
			}
			h := int(binary.BigEndian.Uint16(b[i+5:]))
			w := int(binary.BigEndian.Uint16(b[i+7:]))
			return w, h, w > 0 && h > 0
		}
		i += 2 + seg
	}
	return 0, 0, false
}
