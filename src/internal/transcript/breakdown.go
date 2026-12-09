package transcript

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding"
	"encoding/hex"
	"hash"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Category is one context-window category of the transcript breakdown
// (CONTRACT §1 names via String).
type Category int

const (
	SystemPrompt Category = iota
	BuiltinTools
	MCPTools
	MemoryReminders
	InjectedSystem
	UserInput
	AssistantText
	Thinking
	ToolCalls
	ToolResults
	ToolAdditions
	Images
	Other
	NumCategories
)

var categoryNames = [NumCategories]string{
	"system_prompt", "builtin_tools", "mcp_tools", "memory_reminders", "injected_system",
	"user_input", "assistant_text", "thinking", "tool_calls", "tool_results",
	"tool_additions", "images", "other",
}

func (c Category) String() string {
	if c < 0 || c >= NumCategories {
		return "other"
	}
	return categoryNames[c]
}

// IsMessage reports whether c is a message-level category (CONTRACT §2 children).
func (c Category) IsMessage() bool { return c >= MemoryReminders && c < NumCategories }

// CategoryByName maps a CONTRACT name back to its Category.
func CategoryByName(name string) (Category, bool) {
	for i, n := range categoryNames {
		if n == name {
			return Category(i), true
		}
	}
	return 0, false
}

// Chars is a per-category character count (Python len(): Unicode code points).
type Chars [NumCategories]int

func (c Chars) Total() int {
	t := 0
	for _, v := range c {
		t += v
	}
	return t
}

func (c Chars) MessageTotal() int {
	t := 0
	for i, v := range c {
		if Category(i).IsMessage() {
			t += v
		}
	}
	return t
}

// counts is the per-message state: Chars plus direct token estimates that do
// not go through the chars/token ratio (images per resolution tier, documents).
type counts [numSlots]int

const (
	slotImgStd    = int(NumCategories) + iota // image tokens, standard tier
	slotImgHigh                               // image tokens, high-resolution tier
	slotDocTokens                             // document (PDF) tokens
	numSlots
)

func (c *counts) add(o *counts) {
	for i := range c {
		c[i] += o[i]
	}
}

// RequestSample is one reconstructed API request with its exact input usage.
type RequestSample struct {
	ID           string
	Timestamp    time.Time
	Version      string
	QuerySource  string
	Model        string
	Chars        Chars
	Tokens       Chars // direct token estimates (Images, Other=documents), not chars
	Exact        int
	Messages     int
	MissingBlobs int
	ChainMissing int
	FreshChain   bool
	Trusted      bool
	Untrusted    string
}

// GateStatus is the format gate's view of a transcript.
type GateStatus struct {
	OK       bool
	Reason   string
	Version  string
	Requests int
	Rejected int
}

type shapeChars struct{ system, builtin, mcp int }

type openMerge struct {
	h         *dualHash
	lastJSKey [32]byte
	jsOwned   bool // lastJSKey was inserted by this merge
	n         int  // blocks appended
	chars     counts
	lastKey   [32]byte
	owned     bool // lastKey was inserted by this merge (not by a blob or another row)
	slot      int32
	seq       uint64
}

type pendingReq struct {
	sample   RequestSample
	hasShape bool
}

const (
	maxOpenMerges = 256
	// maxMessages caps the message table of a long-lived Reconstructor (the
	// collector keeps one per agent for days). Beyond it, only the live chain
	// plus the keepRecent newest messages survive; same rule as the Python
	// port's _BD_MAX_MESSAGES/_BD_KEEP_RECENT.
	maxMessages = 20000
	keepRecent  = 1024
)

// Reconstructor rebuilds every API request of one transcript from its
// api-request/-shape/-blob rows plus the ordinary user/assistant rows, keeping
// only per-message character counts (never message text).
type Reconstructor struct {
	msgIndex map[[32]byte]int32
	msgChars []counts
	shapes   map[string]shapeChars
	open     map[string]*openMerge
	seq      uint64

	userRun       *dualHash
	userRunRows   int
	userRunBlocks int
	userRunChars  counts

	prevID      string
	prevChain   []int32
	prevMsg     counts
	prevMissing int
	prevTaint   string

	cur    *pendingReq
	latest RequestSample
	hasLat bool

	status GateStatus
	buf    []byte
	prunes int
}

func NewReconstructor() *Reconstructor {
	return &Reconstructor{
		msgIndex: make(map[[32]byte]int32),
		shapes:   make(map[string]shapeChars),
		open:     make(map[string]*openMerge),
		status:   GateStatus{OK: true},
	}
}

func (r *Reconstructor) Status() GateStatus { return r.status }

func (r *Reconstructor) Latest() (RequestSample, bool) { return r.latest, r.hasLat }

func (r *Reconstructor) reject(reason string) {
	r.status.Rejected++
	r.status.OK = false
	r.status.Reason = reason
}

// FeedReaderFunc feeds every complete line of rd, calling fn for each emitted
// sample, and returns the bytes consumed up to and including the last '\n'.
func (r *Reconstructor) FeedReaderFunc(rd io.Reader, fn func(RequestSample)) (int64, error) {
	br := bufio.NewReaderSize(rd, 1<<16)
	var consumed int64
	for {
		line, err := br.ReadSlice('\n')
		if err == bufio.ErrBufferFull {
			r.buf = append(r.buf[:0], line...)
			for err == bufio.ErrBufferFull {
				line, err = br.ReadSlice('\n')
				r.buf = append(r.buf, line...)
			}
			line = r.buf
		}
		if err != nil {
			if err == io.EOF {
				return consumed, nil
			}
			return consumed, err
		}
		consumed += int64(len(line))
		if s, ok := r.Feed(line); ok && fn != nil {
			fn(s)
		}
		if cap(r.buf) > 1<<20 {
			r.buf = nil
		}
	}
}

// FeedReader is FeedReaderFunc returning only the latest sample of this call.
func (r *Reconstructor) FeedReader(rd io.Reader) (int64, RequestSample, bool, error) {
	var last RequestSample
	got := false
	n, err := r.FeedReaderFunc(rd, func(s RequestSample) { last, got = s, true })
	return n, last, got, err
}

var (
	typeKey = []byte(`"type"`)
)

// Feed consumes one complete JSONL line.
func (r *Reconstructor) Feed(line []byte) (RequestSample, bool) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 || !bytes.Contains(line, typeKey) {
		return RequestSample{}, false
	}
	v, err := parseJSON(line)
	if err != nil || v.kind != jObj {
		return RequestSample{}, false
	}
	t, _ := v.get("type").str()
	switch t {
	case "api-request-shape":
		r.feedShape(&v)
	case "api-request-blob":
		r.feedBlob(&v)
	case "api-request":
		r.feedRequest(&v)
	case "user":
		r.feedUser(&v)
	case "assistant":
		return r.feedAssistant(&v)
	}
	return RequestSample{}, false
}

func (r *Reconstructor) feedShape(v *jval) {
	h, ok := v.get("shapeHash").str()
	shape := v.get("shape")
	sys := shape.get("system")
	tools := shape.get("tools")
	if !ok || sys == nil || (sys.kind != jArr && sys.kind != jStr) || tools == nil || tools.kind != jArr {
		r.reject("malformed api-request-shape")
		return
	}
	sc := shapeChars{system: pyL(sys)}
	all := pyL(tools)
	for i := range tools.arr {
		t := &tools.arr[i]
		if name, _ := t.get("name").str(); strings.HasPrefix(name, "mcp__") {
			sc.mcp += pyL(t)
		}
	}
	sc.builtin = all - sc.mcp
	r.shapes[h] = sc
}

func (r *Reconstructor) insert(key [32]byte, ch *counts) {
	if _, ok := r.msgIndex[key]; ok {
		return
	}
	r.msgIndex[key] = int32(len(r.msgChars))
	r.msgChars = append(r.msgChars, *ch)
}

func (r *Reconstructor) feedBlob(v *jval) {
	hs, _ := v.get("hash").str()
	msg := v.get("message")
	key, ok := decodeHash(hs)
	role, rok := msg.get("role").str()
	content := msg.get("content")
	if !ok || !rok || content == nil {
		r.reject("malformed api-request-blob")
		return
	}
	var ch counts
	messageChars(role, content, &ch)
	r.insert(key, &ch)
}

func decodeHash(s string) ([32]byte, bool) {
	var k [32]byte
	if len(s) != 64 {
		return k, false
	}
	if _, err := hex.Decode(k[:], []byte(s)); err != nil {
		return k, false
	}
	return k, true
}

func (r *Reconstructor) feedUser(v *jval) {
	m := v.get("message")
	if m == nil || m.kind != jObj {
		return
	}
	c := m.get("content")
	if c == nil {
		return
	}
	var ch counts
	messageChars("user", c, &ch)
	buf := appendCanon(append(r.buf[:0], `{"content":`...), c)
	buf = append(buf, `,"role":"user"}`...)
	r.insert(sha256.Sum256(buf), &ch)
	if hasJSDiff(c) {
		buf = appendCanonJS(append(buf[:0], `{"content":`...), c)
		buf = append(buf, `,"role":"user"}`...)
		r.insert(sha256.Sum256(buf), &ch)
	}
	if c.kind == jStr {
		buf = append(buf[:0], `{"content":[{"text":`...)
		buf = appendPyString(buf, c.s)
		buf = append(buf, `,"type":"text"}],"role":"user"}`...)
		r.insert(sha256.Sum256(buf), &ch)
	}
	r.buf = buf[:0]
	r.extendUserRun(c, &ch)
}

var userSuffix = []byte(`],"role":"user"}`)

// extendUserRun indexes the merged form of consecutive user rows. Claude Code
// sends parallel tool results (one transcript row each) as ONE user message
// whose content is the rows' blocks concatenated, and omits its blob; the
// prototype missed these (~3% of tail hashes corpus-wide, up to 7% per file,
// all resolved by this rule).
func (r *Reconstructor) extendUserRun(c *jval, ch *counts) {
	var blocks []jval
	switch c.kind {
	case jStr:
		blocks = []jval{{kind: jObj, obj: []jkv{{"type", jval{kind: jStr, s: "text"}}, {"text", *c}}}}
	case jArr:
		blocks = c.arr
	default:
		r.userRun = nil
		return
	}
	if r.userRun == nil {
		r.userRun = newDualHash(`{"content":[`)
		r.userRunRows, r.userRunBlocks, r.userRunChars = 0, 0, counts{}
	}
	for i := range blocks {
		r.buf = r.userRun.writeBlock(r.userRunBlocks > 0, &blocks[i], r.buf)
		r.userRunBlocks++
	}
	r.userRunRows++
	r.userRunChars.add(ch)
	if r.userRunRows >= 2 {
		key, jsKey, hasJS := r.userRun.sums(userSuffix)
		r.insert(key, &r.userRunChars)
		if hasJS {
			r.insert(jsKey, &r.userRunChars)
		}
	}
}

// dualHash is a running canonical-JSON sha256 in Python number formatting
// plus, from the first block whose JS rendering differs, a JS-formatted twin
// (see jsNumber). Blocks without such numbers serialise identically in both.
type dualHash struct{ py, js hash.Hash }

func newDualHash(prefix string) *dualHash {
	d := &dualHash{py: sha256.New()}
	d.py.Write([]byte(prefix))
	return d
}

func cloneHash(h hash.Hash) hash.Hash {
	state, _ := h.(encoding.BinaryMarshaler).MarshalBinary()
	c := sha256.New()
	_ = c.(encoding.BinaryUnmarshaler).UnmarshalBinary(state)
	return c
}

func (d *dualHash) writeBlock(sep bool, v *jval, scratch []byte) []byte {
	buf := scratch[:0]
	if sep {
		buf = append(buf, ',')
	}
	buf = appendCanon(buf, v)
	if hasJSDiff(v) {
		if d.js == nil {
			d.js = cloneHash(d.py)
		}
		jb := buf[len(buf):]
		if sep {
			jb = append(jb, ',')
		}
		jb = appendCanonJS(jb, v)
		d.js.Write(jb)
	} else if d.js != nil {
		d.js.Write(buf)
	}
	d.py.Write(buf)
	return buf[:0]
}

// sums returns the Python-format key and, when it differs, the JS-format key.
func (d *dualHash) sums(suffix []byte) (py, js [32]byte, hasJS bool) {
	py = sumWithSuffix(d.py, suffix)
	if d.js != nil {
		return py, sumWithSuffix(d.js, suffix), true
	}
	return py, py, false
}

// sumWithSuffix returns the sha256 of everything written to h plus suffix,
// leaving h itself unchanged.
func sumWithSuffix(h hash.Hash, suffix []byte) [32]byte {
	state, _ := h.(encoding.BinaryMarshaler).MarshalBinary()
	tmp := sha256.New()
	_ = tmp.(encoding.BinaryUnmarshaler).UnmarshalBinary(state)
	tmp.Write(suffix)
	var key [32]byte
	copy(key[:], tmp.Sum(nil))
	return key
}

var assistantSuffix = []byte(`],"role":"assistant"}`)

func (r *Reconstructor) feedAssistant(v *jval) (RequestSample, bool) {
	r.userRun = nil
	m := v.get("message")
	if m == nil || m.kind != jObj {
		return RequestSample{}, false
	}
	if id, ok := m.get("id").str(); ok {
		if c := m.get("content"); c != nil {
			r.mergeAssistant(id, c)
		}
	}
	if r.cur == nil {
		return RequestSample{}, false
	}
	u := m.get("usage")
	in, _ := u.get("input_tokens").int()
	cr, _ := u.get("cache_read_input_tokens").int()
	cc, _ := u.get("cache_creation_input_tokens").int()
	exact := in + cr + cc
	if exact == 0 {
		return RequestSample{}, false
	}
	if !r.cur.hasShape || exact == r.cur.sample.Exact {
		r.cur.sample.Exact = exact
		return RequestSample{}, false
	}
	r.cur.sample.Exact = exact
	r.latest, r.hasLat = r.cur.sample, true
	return r.cur.sample, true
}

func (r *Reconstructor) mergeAssistant(id string, c *jval) {
	var blocks []jval
	if c.kind == jStr {
		blocks = []jval{{kind: jObj, obj: []jkv{{"type", jval{kind: jStr, s: "text"}}, {"text", *c}}}}
	} else if c.kind == jArr {
		blocks = c.arr
	} else {
		return
	}
	om := r.open[id]
	if om == nil {
		if len(r.open) >= maxOpenMerges {
			r.evictOldestMerge()
		}
		om = &openMerge{h: newDualHash(`{"content":[`), slot: -1}
		r.open[id] = om
	}
	r.seq++
	om.seq = r.seq
	for i := range blocks {
		r.buf = om.h.writeBlock(om.n > 0, &blocks[i], r.buf)
		om.n++
		blockChars("assistant", &blocks[i], &om.chars)
	}

	key, jsKey, hasJS := om.h.sums(assistantSuffix)
	if om.jsOwned && (!hasJS || jsKey != om.lastJSKey) {
		delete(r.msgIndex, om.lastJSKey)
		om.jsOwned = false
	}
	defer func() {
		if !hasJS || om.jsOwned {
			return
		}
		om.lastJSKey = jsKey
		if _, exists := r.msgIndex[jsKey]; exists {
			return
		}
		if slot, ok := r.msgIndex[key]; ok {
			r.msgIndex[jsKey] = slot
			om.jsOwned = true
		}
	}()

	if om.owned && key != om.lastKey {
		// Only the fully merged message is indexed (as the prototype does):
		// retract the shorter prefix this merge registered earlier.
		delete(r.msgIndex, om.lastKey)
	}
	om.lastKey = key
	if _, exists := r.msgIndex[key]; exists {
		om.owned = false
		return
	}
	om.owned = true
	if om.slot >= 0 {
		r.msgChars[om.slot] = om.chars
		r.msgIndex[key] = om.slot
		return
	}
	om.slot = int32(len(r.msgChars))
	r.msgIndex[key] = om.slot
	r.msgChars = append(r.msgChars, om.chars)
}

// pruneThreshold bounds the message slot table: maxMessages, or twice the live
// chain when that is larger. A chain that alone exceeds maxMessages (an extreme
// 1M-context lead) keeps the table above the cap after pruning, and must not
// re-trigger an O(n log n) prune on every request. Slots, not index keys, are
// counted: one message can carry several keys (string/list/JS/run forms).
func pruneThreshold(chainLen int) int { return max(maxMessages, 2*chainLen) }

// prune keeps the previous request's chain plus the keepRecent newest message
// slots, drops every other index key, and compacts the slot table. A message
// pruned here that a later request references again counts as missing.
func (r *Reconstructor) prune() {
	r.prunes++
	slots := make([]int, 0, len(r.msgIndex))
	seen := make(map[int32]bool, len(r.msgIndex))
	for _, v := range r.msgIndex {
		if !seen[v] {
			seen[v] = true
			slots = append(slots, int(v))
		}
	}
	sort.Ints(slots)
	keep := make(map[int32]bool, keepRecent+len(r.prevChain))
	for _, v := range slots[max(len(slots)-keepRecent, 0):] {
		keep[int32(v)] = true
	}
	for _, v := range r.prevChain {
		keep[v] = true
	}
	order := make([]int, 0, len(keep))
	for v := range keep {
		order = append(order, int(v))
	}
	sort.Ints(order)
	remap := make(map[int32]int32, len(order))
	chars := make([]counts, len(order))
	for n, old := range order {
		remap[int32(old)] = int32(n)
		chars[n] = r.msgChars[old]
	}
	for k, v := range r.msgIndex {
		if nv, ok := remap[v]; ok {
			r.msgIndex[k] = nv
		} else {
			delete(r.msgIndex, k)
		}
	}
	chain := make([]int32, len(r.prevChain))
	for i, v := range r.prevChain {
		chain[i] = remap[v]
	}
	for _, om := range r.open {
		if om.slot < 0 {
			continue
		}
		if nv, ok := remap[om.slot]; ok {
			om.slot = nv
		} else {
			om.slot, om.owned = -1, false
		}
	}
	r.msgChars, r.prevChain = chars, chain
}

func (r *Reconstructor) evictOldestMerge() {
	var oldID string
	var oldSeq uint64
	for id, om := range r.open {
		if oldID == "" || om.seq < oldSeq {
			oldID, oldSeq = id, om.seq
		}
	}
	delete(r.open, oldID)
}

func (r *Reconstructor) feedRequest(v *jval) {
	r.status.Requests++
	id, idOK := v.get("id").str()
	ver, verOK := v.get("version").str()
	sh, shOK := v.get("shapeHash").str()
	ts, tsOK := v.get("timestamp").str()
	tail := v.get("tail")
	keepV := v.get("keep")
	keep, keepOK := keepV.int()
	if keepV == nil {
		keep, keepOK = 0, true
	}
	tailOK := tail != nil && tail.kind == jArr
	if tailOK {
		for i := range tail.arr {
			if tail.arr[i].kind != jStr {
				tailOK = false
				break
			}
		}
	}
	if !idOK || !shOK || !tailOK || !keepOK || keep < 0 {
		r.reject("malformed api-request")
		r.prevID, r.prevChain, r.prevMsg, r.prevMissing = "", nil, counts{}, 0
		r.cur = nil
		return
	}
	r.status.Version = ver

	taint := ""
	if !verOK || !versionSupported(ver) {
		taint = "unsupported version " + strconv.Quote(ver)
		r.reject(taint)
	}
	stamp, err := time.Parse(time.RFC3339Nano, ts)
	if !tsOK || err != nil {
		taint = "malformed api-request timestamp"
		r.reject(taint)
	}

	base, hasBase := v.get("base").str()
	fresh := !hasBase || keep == 0
	var baseChain []int32
	var baseMsg counts
	baseMissing := 0
	if hasBase && base == r.prevID && r.prevID != "" {
		baseChain, baseMsg, baseMissing = r.prevChain, r.prevMsg, r.prevMissing
		if taint == "" && !fresh {
			taint = r.prevTaint
		}
	} else if hasBase && keep > 0 {
		if taint == "" {
			taint = "api-request base not found"
		}
	}
	if keep > len(baseChain) {
		// Unresolved tail hashes are dropped from the chain (as the prototype
		// does), so a later keep can exceed it by up to the missing count;
		// that is covered by the ChainMissing threshold below.
		if taint == "" && hasBase && keep > len(baseChain)+baseMissing {
			taint = "api-request keep exceeds base chain"
		}
		keep = len(baseChain)
	}

	var msg counts
	if keep == len(baseChain) {
		msg = baseMsg
	} else {
		for _, ix := range baseChain[:keep] {
			msg.add(&r.msgChars[ix])
		}
	}
	// Only the previous chain is ever a base (corpus: base is always the
	// immediately preceding request), so extending its backing array in place
	// is safe and keeps a long session O(messages), not O(requests*messages).
	chain := baseChain[:keep]
	missing := 0
	for i := range tail.arr {
		key, ok := decodeHash(tail.arr[i].s)
		ix, found := r.msgIndex[key]
		if !ok || !found {
			missing++
			continue
		}
		chain = append(chain, ix)
		msg.add(&r.msgChars[ix])
	}
	chainMissing := missing
	if !fresh {
		chainMissing += baseMissing
	}

	sc, hasShape := r.shapes[sh]
	if !hasShape && taint == "" {
		taint = "unknown shapeHash"
	}
	chainTaint := taint
	if chainTaint == "unknown shapeHash" {
		chainTaint = "" // the shape affects only this request, not the message chain
	}
	r.prevID, r.prevChain, r.prevMsg, r.prevMissing, r.prevTaint = id, chain, msg, chainMissing, chainTaint
	if len(r.msgChars) > pruneThreshold(len(r.prevChain)) {
		r.prune()
	}

	s := RequestSample{
		ID: id, Timestamp: stamp, Version: ver, Messages: len(chain),
		MissingBlobs: missing, ChainMissing: chainMissing, FreshChain: fresh,
	}
	s.QuerySource, _ = v.get("querySource").str()
	s.Model, _ = v.get("params").get("model").str()
	copy(s.Chars[:], msg[:NumCategories])
	s.Tokens[Images] = msg[slotImgStd]
	if highResModel(s.Model) {
		s.Tokens[Images] = msg[slotImgHigh]
	}
	s.Tokens[Other] = msg[slotDocTokens]
	s.Chars[SystemPrompt] += sc.system
	s.Chars[BuiltinTools] += sc.builtin
	s.Chars[MCPTools] += sc.mcp
	if taint == "" && chainMissing*20 > len(chain) {
		taint = "unresolved message blobs: " + strconv.Itoa(chainMissing) + " of " + strconv.Itoa(len(chain)+chainMissing)
	}
	s.Trusted = taint == ""
	s.Untrusted = taint
	if s.Trusted && r.status.Reason != "" && fresh {
		r.status.OK, r.status.Reason = true, ""
	}
	r.cur = &pendingReq{sample: s, hasShape: hasShape}
}

// versionSupported is the version half of the format gate: 2.1.x, x >= 300.
func versionSupported(v string) bool {
	p := strings.SplitN(v, ".", 3)
	if len(p) != 3 || p[0] != "2" || p[1] != "1" {
		return false
	}
	end := 0
	for end < len(p[2]) && p[2][end] >= '0' && p[2][end] <= '9' {
		end++
	}
	n, err := strconv.Atoi(p[2][:end])
	return err == nil && n >= 300
}

// messageChars counts one message's content per category (reconstruct.py cats_of_message).
func messageChars(role string, content *jval, out *counts) {
	if content.kind == jStr {
		b := jval{kind: jObj, obj: []jkv{{"type", jval{kind: jStr, s: "text"}}, {"text", *content}}}
		blockChars(role, &b, out)
		return
	}
	if content.kind != jArr {
		return
	}
	for i := range content.arr {
		blockChars(role, &content.arr[i], out)
	}
}

const reminderPrefix = "<system-reminder>"

func blockChars(role string, b *jval, out *counts) {
	if b.kind != jObj {
		out[Other] += canonLen(b)
		return
	}
	t, _ := b.get("type").str()
	switch t {
	case "text":
		txt := b.get("text")
		n := pyL(txt)
		switch {
		case role == "system":
			out[InjectedSystem] += n
		case role == "user" && txt != nil && txt.kind == jStr && strings.HasPrefix(strings.TrimLeftFunc(txt.s, pyIsSpace), reminderPrefix):
			out[MemoryReminders] += n
		case role == "user":
			out[UserInput] += n
		default:
			out[AssistantText] += n
		}
	case "thinking":
		out[Thinking] += pyL(b.get("thinking")) + pyL(b.get("signature"))
	case "redacted_thinking":
		out[Thinking] += pyL(b.get("data"))
	case "tool_use":
		in := b.get("input")
		n := 2 // the prototype's default {}
		if in != nil {
			n = pyL(in)
		}
		out[ToolCalls] += n + pyL(b.get("name")) + 40
	case "tool_result":
		out[ToolResults] += toolResultChars(b.get("content"), out)
	case "tool_addition":
		out[ToolAdditions] += canonLen(b)
	case "image":
		addImage(b, out)
	case "document":
		if !addDocument(b, out) {
			out[Other] += canonLen(b)
		}
	default:
		out[Other] += canonLen(b)
	}
}
