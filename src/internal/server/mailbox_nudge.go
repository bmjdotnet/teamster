package server

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/bmjdotnet/teamster/internal/hook"
	"github.com/bmjdotnet/teamster/internal/mailbox"
	"github.com/bmjdotnet/teamster/internal/mailbox/wake"
	mcpmailbox "github.com/bmjdotnet/teamster/internal/mcp/mailbox"
)

const (
	mailboxDepthThrottle = 2 * time.Second
	mailboxNudgeNoTurn   = 60 * time.Second
	mailboxStoreTimeout  = 2 * time.Second
	mailboxDepthTimeout  = 200 * time.Millisecond
	mailboxNudgeStateTTL = time.Hour
)

// pokeRe matches the poke text mailbox_queue hands back for the sender to
// relay in SendMessage: `[mailbox] check in: mailbox_checkin(agent="<name>")`. It only classifies a message as poke-shaped
// for the mismatch log; the stamp gate is the exact PokeFor match.
var pokeRe = regexp.MustCompile(`^\s*\[mailbox\]\s*check in:\s*mailbox_checkin\(agent="([^"]*)"\)\s*$`)

// mailboxCaller resolves the mailbox scope and name of the agent behind a
// hook event, the same way the transport stash does.
func (s *Server) mailboxCaller(event hook.HookEvent, data map[string]interface{}) (root, name string) {
	root = s.mailboxRootFor(event, data)
	name = mailbox.NormalizeName(s.mailboxAgentName(event, data))
	if name == "" {
		name = mcpmailbox.LeadName
	}
	return root, name
}

// stampMailboxPoke records last_poke_at when a SendMessage carries the
// mailbox poke literal. Best-effort and asynchronous: it never delays the
// hook response.
func (s *Server) stampMailboxPoke(event hook.HookEvent, data map[string]interface{}, advisory string) {
	if s.mailboxStore == nil || event.HookEventName != "PreToolUse" || event.ToolName != "SendMessage" || event.SessionID == "" {
		return
	}
	input := normaliseToolInput(event.ToolInput)
	msg, _ := input["message"].(string)
	rawTo, _ := input["to"].(string)
	rawTo = strings.TrimLeft(strings.TrimSpace(rawTo), "@ ")
	to := mailbox.NormalizeName(rawTo)
	if to == "" || to == "*" {
		return
	}
	root, _ := s.mailboxCaller(event, data)
	st := s.mailboxStore
	eng := s.wakeEngine
	// Load-bearing: rawTo must be computed as TrimLeft(TrimSpace(to), "@ "), the
	// same order handleQueue's strArg+TrimLeft uses to mint the poke. Without
	// the TrimSpace first, a trailing space lands inside agent="..." where
	// TrimSpace(msg) cannot reach, and the server would reject its own poke.
	if !strings.EqualFold(strings.TrimSpace(msg), mcpmailbox.PokeFor(rawTo).Message) {
		if m := pokeRe.FindStringSubmatch(msg); m != nil && eng != nil {
			named := mailbox.NormalizeName(m[1])
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), mailboxStoreTimeout)
				defer cancel()
				eng.PokeMismatch(ctx, root, to, named)
			}()
		}
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), mailboxStoreTimeout)
		defer cancel()
		if err := st.SetLastPokeAt(ctx, root, to, time.Now()); err != nil {
			slog.Warn("mailbox set last_poke_at", "root", root, "to", to, "error", err)
		}
		if eng != nil {
			eng.PokeSent(ctx, root, to, advisory)
		}
	}()
}

type mailboxNudgeState struct {
	checkedAt   time.Time
	checkedTurn time.Time
	nudgedAt    time.Time
	nudgedTurn  time.Time
	nudged      bool
}

// mailboxNudger injects (until it has nudged once in a turn it keeps checking,
// at most every mailboxDepthThrottle)  "mailbox: N item(s) waiting" at an agent's first
// PreToolUse of a turn when its mailbox holds undelivered mail.
type mailboxNudger struct {
	mu    sync.Mutex
	state map[string]*mailboxNudgeState
}

// nudgeMessage builds the additionalContext text; exported wording is pinned
// by tests and mirrored in teammate-guide.md.
func mailboxNudgeMessage(depth int, hasStop bool, name string) string {
	if text, ok := wake.WakeText(depth, hasStop, name); ok {
		return text
	}
	stop := ""
	if hasStop {
		stop = ", including a STOP request"
	}
	return fmt.Sprintf("mailbox: %d item(s) waiting%s — call mailbox_checkin(agent=%q)", depth, stop, name)
}

// mailboxNudge returns the nudge text for this PreToolUse, or "".
func (s *Server) mailboxNudge(event hook.HookEvent, data map[string]interface{}) string {
	rt, _ := data["_runtime"].(string)
	nudgeEvent := (rt != "codex" && event.HookEventName == "PreToolUse") || (rt == "codex" && event.HookEventName == "PostToolUse")
	if s.mailboxStore == nil || !nudgeEvent || event.SessionID == "" ||
		strings.HasPrefix(event.ToolName, mailboxToolPrefix) {
		return ""
	}
	root, name := s.mailboxCaller(event, data)
	key := root + "|" + name
	turn := s.turnStates.GetTurnState(event.SessionID, resolvedAgentName(data, event.AgentType)).TurnStart
	now := time.Now()

	n := &s.mailboxNudger
	n.mu.Lock()
	if n.state == nil {
		n.state = make(map[string]*mailboxNudgeState)
	}
	if len(n.state) > 64 {
		for k, v := range n.state {
			if now.Sub(v.checkedAt) > mailboxNudgeStateTTL {
				delete(n.state, k)
			}
		}
	}
	st := n.state[key]
	if st == nil {
		st = &mailboxNudgeState{}
		n.state[key] = st
	}
	if st.nudged {
		sameTurn := !turn.IsZero() && turn.Equal(st.nudgedTurn)
		if sameTurn || (turn.IsZero() && now.Sub(st.nudgedAt) < mailboxNudgeNoTurn) {
			n.mu.Unlock()
			return ""
		}
	}
	if turn.Equal(st.checkedTurn) && now.Sub(st.checkedAt) < mailboxDepthThrottle {
		n.mu.Unlock()
		return ""
	}
	st.checkedAt, st.checkedTurn = now, turn
	n.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), mailboxDepthTimeout)
	defer cancel()
	res, err := s.mailboxStore.Depth(ctx, root, name)
	if err != nil || len(res) == 0 || res[0].Depth <= 0 {
		return ""
	}

	n.mu.Lock()
	st.nudged, st.nudgedAt, st.nudgedTurn = true, now, turn
	n.mu.Unlock()
	return mailboxNudgeMessage(res[0].Depth, res[0].HasStop, name)
}
