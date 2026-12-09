// Package mailbox implements the mailbox MCP tool handlers. It is
// transport-agnostic: no imports from internal/server.
package mailbox

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	mb "github.com/bmjdotnet/teamster/internal/mailbox"
	"github.com/bmjdotnet/teamster/internal/mailbox/wake"
)

// LeadName is the mailbox alias of the lead, which carries no agent_type.
const LeadName = "team-lead"

// ReservedPrefix begins every name only hookd may assign. It is outside the set
// a wakeable agent name can contain (wake.NameRe is ^[a-z0-9._-]{1,64}$), and
// handleToolCall refuses any verified caller name that begins with it and any
// recipient that does, so no real agent can ever hold or be addressed as a
// reserved name: the collision is impossible by construction, not unlikely.
const ReservedPrefix = "~"

// UnverifiedName is the sender of every call whose identity hookd did not
// verify. It is not LeadName and not a name any agent can hold.
const UnverifiedName = ReservedPrefix + "unverified"

// Package-level wiring set once by the composition root (hookd). Both are
// optional: with no resolver the caller's session id is the session root; with
// no observer no feed events are posted.
var (
	observer *Observer
	// rootResolver maps a caller session id to its lineage root.
	rootResolver func(sessionID string) string
	// wakeEngine decides and performs the recipient wake. Nil means legacy
	// behaviour: unreachable/channel_disabled and an always-present poke.
	wakeEngine *wake.Engine
)

// SetWakeEngine installs the wake engine.
func SetWakeEngine(e *wake.Engine) { wakeEngine = e }

// SetObserver installs the MailboxEvent poster.
func SetObserver(o *Observer) { observer = o }

// SetSessionRootResolver installs the session-id -> lineage-root resolver.
func SetSessionRootResolver(f func(sessionID string) string) { rootResolver = f }

// ToolDefs lists the five mailbox tools with their JSON inputSchemas.
var ToolDefs = []map[string]interface{}{
	{
		"name":        "mailbox_queue",
		"description": "Append one mail to an agent's mailbox. This stores the mail; it does not always wake the recipient, so read `wake_hint`. `poke_required`: the result carries a `poke` {to, message}; relay exactly that via SendMessage and nothing else. `will_wake` (a wake was sent, is in flight, or the recipient is mid-turn), `poke_pending` (an earlier poke is still unread) and `no_delivery_path` (the mail waits for the recipient's next check-in; `wake_reason` says why): send nothing. In-process teammates and recipients on another host are not woken by the mailbox. Put substance in the body (up to 32768 bytes), not in your turn result, which Claude Code truncates. Names are case-insensitive and a leading @ is ignored.",
		"inputSchema": map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"to":    map[string]interface{}{"type": "string", "description": "Recipient agent name (team-lead for the lead)."},
				"body":  map[string]interface{}{"type": "string", "minLength": 1, "maxLength": mb.MaxBodyBytes, "description": "Mail content. The cap is 32768 bytes, not characters."},
				"wu_id": map[string]interface{}{"type": "string", "description": "Optional opaque work unit reference."},
				"class": map[string]interface{}{"type": "string", "enum": []string{mb.ClassNormal, mb.ClassStop}},
			},
			"required":             []string{"to", "body"},
			"additionalProperties": false,
		},
	},
	{
		"name":        "mailbox_checkin",
		"description": "Pull all undelivered mail for your own mailbox (agent must be your own name; others are rejected with FORBIDDEN), oldest first, and mark it delivered. An empty stack is the normal result when nothing is waiting.",
		"inputSchema": map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"agent":             map[string]interface{}{"type": "string"},
				"include_delivered": map[string]interface{}{"type": "integer", "minimum": 0, "maximum": mb.MaxUndelivered},
			},
			"required":             []string{"agent"},
			"additionalProperties": false,
		},
	},
	{
		"name":        "mailbox_depth",
		"description": "Read-only: undelivered count, oldest unread age, last check-in and pending-stop flag for one agent, or every mailbox in the assembly when agent is omitted.",
		"inputSchema": map[string]interface{}{
			"type":                 "object",
			"properties":           map[string]interface{}{"agent": map[string]interface{}{"type": "string"}},
			"additionalProperties": false,
		},
	},
	{
		"name":        "mailbox_inspect",
		"description": "Read-only: depth plus by-sender breakdown, check-ins in the last hour and last poke time, for one agent or all.",
		"inputSchema": map[string]interface{}{
			"type":                 "object",
			"properties":           map[string]interface{}{"agent": map[string]interface{}{"type": "string"}},
			"additionalProperties": false,
		},
	},
	{
		"name":        "mailbox_history",
		"description": "Audit read: metadata for every mail to an agent plus its check-ins. Bodies (if not yet purged) are returned only to that agent or the lead; other callers get metadata only.",
		"inputSchema": map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"agent": map[string]interface{}{"type": "string"},
				"since": map[string]interface{}{"type": "string", "description": "RFC3339 lower bound."},
			},
			"required":             []string{"agent"},
			"additionalProperties": false,
		},
	},
}

// HandleToolCall dispatches a tools/call request from a transport that has NOT
// verified the caller: any identity_verified in its _meta is ignored, so every
// call is the reserved ~unverified sender. The mailbox is served only by hookd
// over HTTP (HandleToolCallHTTP); this twin has no production caller and must not
// become a way to honour a client-set marker.
func HandleToolCall(s mb.MailboxStore, rawParams json.RawMessage) (Result, *CallError) {
	return handleToolCall(s, rawParams, false)
}

// HandleToolCallHTTP is HandleToolCall for hookd's HTTP transport, where hookd
// has already injected _meta from the call's PreToolUse and is the only party
// that sets identity_verified.
func HandleToolCallHTTP(s mb.MailboxStore, rawParams json.RawMessage) (Result, *CallError) {
	return handleToolCall(s, rawParams, true)
}

type caller struct {
	sessionID   string
	sessionRoot string
	name        string // normalized identity: agent_name, agent_type, or team-lead
	// The identity hookd injected, unnormalized, forwarded on feed events so
	// hookd can render them under the caller's roster name, not its mailbox
	// address.
	agentName string
	agentID   string
	agentType string
}

// postEvent sends a MailboxEvent carrying the caller's injected identity.
func postEvent(c caller, record map[string]interface{}) {
	record["mailbox_agent_name"] = c.agentName
	record["mailbox_agent_id"] = c.agentID
	record["mailbox_agent_type"] = c.agentType
	observer.Post(record)
}

func handleToolCall(s mb.MailboxStore, rawParams json.RawMessage, trustMarker bool) (Result, *CallError) {
	var p callParams
	if err := json.Unmarshal(rawParams, &p); err != nil {
		return Result{}, validationErr("invalid params")
	}
	resolveSessionID(&p.Meta)

	var c caller
	if trustMarker && p.Meta.IdentityVerified {
		c = caller{sessionID: p.Meta.SessionID, name: mb.NormalizeName(p.Meta.AgentName),
			agentName: strings.TrimSpace(p.Meta.AgentName), agentID: strings.TrimSpace(p.Meta.AgentID), agentType: strings.TrimSpace(p.Meta.AgentType)}
		if c.name == "" {
			c.name = mb.NormalizeName(p.Meta.AgentType)
		}
		if c.name == "" {
			c.name = LeadName
		}
		if strings.HasPrefix(c.name, ReservedPrefix) {
			return Result{}, validationErr("agent name cannot begin with " + ReservedPrefix + " (reserved for hookd)")
		}
	} else {
		// Fails closed: absence of the marker is the unverified case. Whatever
		// the client says about itself is ignored, so it cannot be team-lead,
		// cannot be a teammate, and passes neither the own-mailbox check on any
		// real mailbox nor the owner-or-lead check for message bodies.
		c = caller{sessionID: p.Meta.SessionID, name: UnverifiedName}
	}
	c.sessionRoot = strings.TrimSpace(p.Meta.SessionRoot)
	if c.sessionRoot == "" {
		c.sessionRoot = c.sessionID
	}
	if p.Meta.SessionRoot == "" && rootResolver != nil && c.sessionID != "" {
		if r := rootResolver(c.sessionID); r != "" {
			c.sessionRoot = r
		}
	}

	switch p.Name {
	case "mailbox_queue", "mailbox_checkin", "mailbox_depth", "mailbox_inspect", "mailbox_history":
	default:
		return Result{}, &CallError{Code: -32601, Message: "unknown tool: " + p.Name}
	}
	if c.sessionRoot == "" {
		return Result{}, validationErr("cannot determine caller session; mailbox scope is the caller's assembly")
	}

	ctx := context.Background()
	switch p.Name {
	case "mailbox_queue":
		return handleQueue(ctx, s, c, p.Arguments)
	case "mailbox_checkin":
		return handleCheckin(ctx, s, c, p.Arguments)
	case "mailbox_depth":
		return handleDepth(ctx, s, c, p.Arguments)
	case "mailbox_inspect":
		return handleInspect(ctx, s, c, p.Arguments)
	default:
		return handleHistory(ctx, s, c, p.Arguments)
	}
}

func strArg(args map[string]interface{}, key string) string {
	v, _ := args[key].(string)
	return strings.TrimSpace(v)
}

// nameArg reads an agent-name argument in canonical form.
func nameArg(args map[string]interface{}, key string) string {
	return mb.NormalizeName(strArg(args, key))
}

// intArg reads an optional integer; JSON numbers arrive as float64.
func intArg(args map[string]interface{}, key string) (int, bool, *CallError) {
	raw, ok := args[key]
	if !ok || raw == nil {
		return 0, false, nil
	}
	f, ok := raw.(float64)
	if !ok || f != float64(int(f)) {
		return 0, false, validationErr(key + " must be an integer")
	}
	return int(f), true, nil
}

func fmtTime(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := t.UTC().Format(time.RFC3339Nano)
	return &s
}

// Poke is the content-free SendMessage that wakes an idle recipient.
type Poke struct {
	To      string `json:"to"`
	Message string `json:"message"`
}

// PokeFor builds the poke for a recipient.
func PokeFor(to string) Poke {
	return Poke{To: to, Message: fmt.Sprintf("[mailbox] check in: mailbox_checkin(agent=\"%s\")", to)}
}

type recipientView struct {
	LastCheckinAt    *string `json:"last_checkin_at"`
	OldestUnreadAgeS int64   `json:"oldest_unread_age_s"`
}

type queueResponse struct {
	ID         int64         `json:"id"`
	Depth      int           `json:"depth"`
	Recipient  recipientView `json:"recipient"`
	Wake       string        `json:"wake"`
	WakeReason string        `json:"wake_reason"`
	WakeHint   string        `json:"wake_hint"`
	Poke       *Poke         `json:"poke,omitempty"`
}

func handleQueue(ctx context.Context, s mb.MailboxStore, c caller, args map[string]interface{}) (Result, *CallError) {
	to := nameArg(args, "to")
	if to == "" {
		return Result{}, validationErr("to is required")
	}
	if strings.HasPrefix(to, ReservedPrefix) {
		return Result{}, validationErr("to cannot begin with " + ReservedPrefix + " (reserved for hookd)")
	}
	// The poke is addressed with the caller's spelling (only "@" and
	// whitespace stripped): SendMessage matches team-config names, which keep
	// their case. Storage keys stay normalized.
	pokeTo := strings.TrimLeft(strArg(args, "to"), "@ ")
	body, _ := args["body"].(string)
	if strings.TrimSpace(body) == "" {
		return Result{}, validationErr("body is required and must be non-empty")
	}
	if len(body) > mb.MaxBodyBytes {
		return Result{}, validationErr(fmt.Sprintf("body exceeds %d byte cap", mb.MaxBodyBytes))
	}
	class := strArg(args, "class")
	if class == "" {
		class = mb.ClassNormal
	}
	if class != mb.ClassNormal && class != mb.ClassStop {
		return Result{}, validationErr(`class must be "normal" or "stop"`)
	}
	m := &mb.Mail{SessionRoot: c.sessionRoot, ToName: to, FromName: c.name, Class: class, Body: body}
	if wu := strArg(args, "wu_id"); wu != "" {
		m.WuID = &wu
	}
	var resp queueResponse
	if wakeEngine == nil {
		id, depth, err := s.Queue(ctx, m)
		if err != nil {
			return Result{}, classifyStoreErr(err)
		}
		poke := PokeFor(pokeTo)
		resp = queueResponse{ID: id, Depth: depth, Wake: mb.WakeUnreachable, WakeReason: mb.ReasonChannelOff, WakeHint: mb.HintPokeRequired, Poke: &poke}
	} else {
		plan := wakeEngine.Plan(ctx, c.sessionRoot, to, class)
		res, err := s.QueueWithWake(ctx, m, plan.Claim)
		if err != nil {
			return Result{}, classifyStoreErr(err)
		}
		out := wakeEngine.AfterQueue(ctx, c.sessionRoot, to, plan, res)
		resp = queueResponse{ID: res.ID, Depth: res.Depth, Wake: out.Wake, WakeReason: out.Reason, WakeHint: out.Hint}
		if out.Poke {
			poke := PokeFor(pokeTo)
			resp.Poke = &poke
		}
	}
	id, depth := resp.ID, resp.Depth
	if ds, err := s.Depth(ctx, c.sessionRoot, to); err == nil && len(ds) == 1 {
		resp.Recipient = recipientView{LastCheckinAt: fmtTime(ds[0].LastCheckinAt), OldestUnreadAgeS: ds[0].OldestUnreadAgeS}
	}
	postEvent(c, map[string]interface{}{
		"session_id":      c.sessionID,
		"tool_name":       "mailbox_queue",
		"_agent_name":     c.name,
		"_tool_tag":       "MAIL",
		"_tool_display":   fmt.Sprintf("queue to __@%s__ (depth: __%d__, __%s__)", to, depth, class),
		"mailbox_to":      to,
		"mailbox_mail_id": id,
		"mailbox_depth":   depth,
		"mailbox_class":   class,
	})
	return JSONResult(resp), nil
}

type itemView struct {
	ID        int64   `json:"id"`
	From      string  `json:"from"`
	At        string  `json:"at"`
	AgeS      int64   `json:"age_s"`
	Class     string  `json:"class"`
	WuID      *string `json:"wu_id"`
	Body      *string `json:"body"`
	BodyBytes int     `json:"body_bytes"`
	Purged    bool    `json:"purged"`
	// BodyWithheld is true when the body exists but this caller may not read it.
	BodyWithheld bool `json:"body_withheld,omitempty"`
}

func viewItems(items []mb.Item) []itemView { return viewItemsFor(items, true) }

// viewItemsFor renders items; withBody false withholds every live body.
func viewItemsFor(items []mb.Item, withBody bool) []itemView {
	out := make([]itemView, 0, len(items))
	for _, it := range items {
		v := itemView{ID: it.ID, From: it.From, At: it.At.UTC().Format(time.RFC3339Nano), AgeS: it.AgeS,
			Class: it.Class, WuID: it.WuID, BodyBytes: it.BodyBytes, Purged: it.Purged}
		if !it.Purged {
			if withBody {
				b := it.Body
				v.Body = &b
			} else {
				v.BodyWithheld = true
			}
		}
		out = append(out, v)
	}
	return out
}

func handleCheckin(ctx context.Context, s mb.MailboxStore, c caller, args map[string]interface{}) (Result, *CallError) {
	agent := nameArg(args, "agent")
	if agent == "" {
		return Result{}, validationErr("agent is required")
	}
	n, _, cerr := intArg(args, "include_delivered")
	if cerr != nil {
		return Result{}, cerr
	}
	if n < 0 || n > mb.MaxUndelivered {
		return Result{}, validationErr(fmt.Sprintf("include_delivered must be 0..%d", mb.MaxUndelivered))
	}
	if c.name == UnverifiedName {
		return Result{}, forbiddenErr("mailbox_checkin is unavailable to this call: its identity is not hook-verified on this transport " +
			"(a caller hookd never saw a PreToolUse for, e.g. Codex or a script), so it is the reserved sender " + UnverifiedName +
			" and cannot check in any mailbox. mailbox_queue still works and the mail is marked as coming from " + UnverifiedName +
			". Hook-verified Claude Code sessions are unaffected.")
	}
	if agent != c.name {
		return Result{}, forbiddenErr(fmt.Sprintf("mailbox_checkin delivers mail, so it is limited to your own mailbox (%q); use mailbox_depth, mailbox_inspect or mailbox_history to look at %q", c.name, agent))
	}
	r, err := s.Checkin(ctx, c.sessionRoot, agent, n)
	if err != nil {
		return Result{}, classifyStoreErr(err)
	}
	postEvent(c, map[string]interface{}{
		"session_id":        c.sessionID,
		"tool_name":         "mailbox_checkin",
		"_agent_name":       c.name,
		"_tool_tag":         "MAIL",
		"_tool_display":     fmt.Sprintf("check in __@%s__ (__%d__ delivered)", agent, len(r.Stack)),
		"mailbox_agent":     agent,
		"mailbox_delivered": len(r.Stack),
		"mailbox_has_stop":  r.HasStop,
	})
	return JSONResult(map[string]interface{}{
		"stack":        viewItems(r.Stack),
		"context":      viewItems(r.Context),
		"has_stop":     r.HasStop,
		"depth_before": r.DepthBefore,
	}), nil
}

type depthView struct {
	Agent            string    `json:"agent"`
	Depth            int       `json:"depth"`
	OldestUnreadAgeS int64     `json:"oldest_unread_age_s"`
	LastCheckinAt    *string   `json:"last_checkin_at"`
	HasStop          bool      `json:"has_stop"`
	Wake             *wakeView `json:"wake,omitempty"`
}

type wakeView struct {
	Reach       string  `json:"reach"`
	Reason      string  `json:"reason"`
	LastWakeAt  *string `json:"last_wake_at"`
	InFlight    bool    `json:"in_flight"`
	Rewakes     int     `json:"rewakes"`
	ExhaustedAt *string `json:"exhausted_at"`
}

func viewWake(w mb.WakeState) *wakeView {
	if w == (mb.WakeState{}) {
		return nil
	}
	return &wakeView{Reach: w.Reach, Reason: w.Reason, LastWakeAt: fmtTime(w.LastWakeAt), InFlight: w.InFlight,
		Rewakes: w.Rewakes, ExhaustedAt: fmtTime(w.ExhaustedAt)}
}

func viewDepth(d mb.DepthResult) depthView {
	return depthView{Agent: d.Agent, Depth: d.Depth, OldestUnreadAgeS: d.OldestUnreadAgeS,
		LastCheckinAt: fmtTime(d.LastCheckinAt), HasStop: d.HasStop, Wake: viewWake(d.Wake)}
}

func handleDepth(ctx context.Context, s mb.MailboxStore, c caller, args map[string]interface{}) (Result, *CallError) {
	ds, err := s.Depth(ctx, c.sessionRoot, nameArg(args, "agent"))
	if err != nil {
		return Result{}, classifyStoreErr(err)
	}
	out := make([]depthView, 0, len(ds))
	for _, d := range ds {
		out = append(out, viewDepth(d))
	}
	return JSONResult(out), nil
}

type senderView struct {
	From        string `json:"from"`
	Undelivered int    `json:"undelivered"`
	LastAt      string `json:"last_at"`
}

type inspectView struct {
	depthView
	OldestUnreadAt   *string      `json:"oldest_unread_at"`
	BySender         []senderView `json:"by_sender"`
	CheckinsLastHour int          `json:"checkins_last_hour"`
	LastPokeAt       *string      `json:"last_poke_at"`
	// S2: compose state_hint from roster, health, and WMS APIs
}

func handleInspect(ctx context.Context, s mb.MailboxStore, c caller, args map[string]interface{}) (Result, *CallError) {
	agent := nameArg(args, "agent")
	rs, err := s.Inspect(ctx, c.sessionRoot, agent)
	if err != nil {
		return Result{}, classifyStoreErr(err)
	}
	out := make([]inspectView, 0, len(rs))
	for _, r := range rs {
		v := inspectView{depthView: viewDepth(r.DepthResult), OldestUnreadAt: fmtTime(r.OldestUnreadAt),
			BySender: []senderView{}, CheckinsLastHour: r.CheckinsLastHour, LastPokeAt: fmtTime(r.LastPokeAt)}
		for _, b := range r.BySender {
			v.BySender = append(v.BySender, senderView{From: b.From, Undelivered: b.Undelivered, LastAt: b.LastAt.UTC().Format(time.RFC3339Nano)})
		}
		out = append(out, v)
	}
	label := agent
	depthSum := 0
	for _, r := range rs {
		depthSum += r.Depth
	}
	if label == "" {
		label = "all"
	}
	postEvent(c, map[string]interface{}{
		"session_id":    c.sessionID,
		"tool_name":     "mailbox_inspect",
		"_agent_name":   c.name,
		"_tool_tag":     "MAIL",
		"_tool_display": fmt.Sprintf("inspect __@%s__ (depth: __%d__)", label, depthSum),
		"mailbox_agent": label,
		"mailbox_depth": depthSum,
	})
	return JSONResult(out), nil
}

func handleHistory(ctx context.Context, s mb.MailboxStore, c caller, args map[string]interface{}) (Result, *CallError) {
	agent := nameArg(args, "agent")
	if agent == "" {
		return Result{}, validationErr("agent is required")
	}
	var since *time.Time
	if raw := strArg(args, "since"); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			return Result{}, validationErr("since must be an RFC3339 timestamp")
		}
		since = &t
	}
	h, err := s.History(ctx, c.sessionRoot, agent, since)
	if err != nil {
		return Result{}, classifyStoreErr(err)
	}
	type mailView struct {
		itemView
		To          string  `json:"to"`
		DeliveredAt *string `json:"delivered_at"`
		CheckinID   *int64  `json:"checkin_id"`
	}
	// Bodies go only to the mailbox's owner or the lead; anyone else gets
	// metadata (F7).
	withBody := c.name == agent || c.name == LeadName
	mail := make([]mailView, 0, len(h.Mail))
	for _, it := range h.Mail {
		mail = append(mail, mailView{itemView: viewItemsFor([]mb.Item{it}, withBody)[0], To: it.To,
			DeliveredAt: fmtTime(it.DeliveredAt), CheckinID: it.CheckinID})
	}
	type checkinView struct {
		ID           int64   `json:"id"`
		At           string  `json:"at"`
		DeliveredIDs []int64 `json:"delivered_ids"`
		DepthBefore  int     `json:"depth_before"`
		OldestAgeS   *int64  `json:"oldest_age_s"`
	}
	cks := make([]checkinView, 0, len(h.Checkins))
	for _, ck := range h.Checkins {
		ids := ck.DeliveredIDs
		if ids == nil {
			ids = []int64{}
		}
		cks = append(cks, checkinView{ID: ck.ID, At: ck.At.UTC().Format(time.RFC3339Nano), DeliveredIDs: ids,
			DepthBefore: ck.DepthBefore, OldestAgeS: ck.OldestAgeS})
	}
	return JSONResult(map[string]interface{}{"mail": mail, "checkins": cks}), nil
}
