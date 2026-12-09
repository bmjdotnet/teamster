package server

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/bmjdotnet/teamster/internal/config"
	"github.com/bmjdotnet/teamster/internal/hook"
	"github.com/bmjdotnet/teamster/internal/mailbox"
	"github.com/bmjdotnet/teamster/internal/mailbox/wake"
	mcpmailbox "github.com/bmjdotnet/teamster/internal/mcp/mailbox"
	"github.com/bmjdotnet/teamster/internal/roster"
	"github.com/bmjdotnet/teamster/internal/store"
)

const (
	mailboxEnforceTimeout = 500 * time.Millisecond
	// mailboxRosterWindow bounds the roster scan to agents seen recently; a
	// teammate idle longer than this is not recognised and gets no note.
	mailboxRosterWindow = 24 * time.Hour
)

func mailboxContentNote(to string) string {
	return fmt.Sprintf("Your SendMessage to @%s carried content. Prefer mailbox_queue(to=%q, body=...): it stores the content, and you send a SendMessage only if the result returns a poke, and then only that poke. "+
		"@%s may be mid-turn and won't see a peer-to-peer message until its turn ends, and stacked messages clog its context; "+
		"mail waits in its mailbox and arrives in order at its next check-in.", to, to, to)
}

func mailboxDuplicatePokeNote(to string) string {
	return fmt.Sprintf("@%s already has an unread poke; it will see all queued mail at its next mailbox_checkin. No need to poke again.", to)
}

func mailboxUnregisteredNote(to string) string {
	return fmt.Sprintf("@%s isn't registered in your team yet. Your queued mail is safe and it will read it at its first mailbox_checkin; skip the poke for now. "+
		"A SendMessage to an unregistered name may be routed by Claude Code to a different session with a similar name.", to)
}

// mailboxSendNote is the soft pushback (mailbox.enforce: warn) on a SendMessage
// PreToolUse to a teammate in the caller's own lineage: a plain-string message
// that is not exactly the poke mailbox_queue returns, or a poke to a recipient
// that has not checked in since its last one. A name with no roster row in the
// caller's lineage but mail queued for it there is a teammate not yet spawned:
// it gets the unregistered note. The call is never blocked, and anything else
// gets "".
func (s *Server) mailboxSendNote(event hook.HookEvent, data map[string]interface{}) string {
	if s.cfg.Mailbox.Enforce == config.MailboxEnforceOff ||
		event.HookEventName != "PreToolUse" || event.ToolName != "SendMessage" || event.SessionID == "" {
		return ""
	}
	input := normaliseToolInput(event.ToolInput)
	rawTo, _ := input["to"].(string)
	msg, isString := input["message"].(string)
	to := strings.TrimLeft(strings.TrimSpace(rawTo), "@ ")
	key := mailbox.NormalizeName(to)
	if !isString || key == "" || key == "*" || key == "main" {
		return ""
	}

	root, caller := s.mailboxCaller(event, data)
	ctx, cancel := context.WithTimeout(context.Background(), mailboxEnforceTimeout)
	defer cancel()
	teammate, inRoot, ok := s.rosterTarget(ctx, root, caller, key)
	if !ok {
		return ""
	}
	if !inRoot {
		if s.hasQueuedMail(ctx, root, key) {
			return mailboxUnregisteredNote(to)
		}
		return ""
	}
	if !teammate {
		return ""
	}
	if !strings.EqualFold(strings.TrimSpace(msg), mcpmailbox.PokeFor(to).Message) {
		return mailboxContentNote(to)
	}
	if s.hasUnreadPoke(ctx, root, key) {
		return mailboxDuplicatePokeNote(to)
	}
	return ""
}

// rosterTarget looks name (normalized) up among roster rows whose lineage root
// is root. teammate: the lead, or an in-process or pane teammate. inRoot: any
// row there, an Agent-tool subagent included. ok is false when the roster
// cannot be read, and callers then stay silent.
func (s *Server) rosterTarget(ctx context.Context, root, caller, name string) (teammate, inRoot, ok bool) {
	if name == mcpmailbox.LeadName {
		return caller != mcpmailbox.LeadName, true, true
	}
	if s.obsStore == nil {
		return false, false, false
	}
	since := time.Now().Add(-mailboxRosterWindow)
	entries, err := s.obsStore.ListRosterEntries(ctx, store.RosterFilter{UpdatedSince: &since})
	if err != nil {
		slog.Debug("mailbox send note: roster lookup failed", "to", name, "error", err)
		return false, false, false
	}
	for _, e := range entries {
		if mailbox.NormalizeName(e.AgentName) != name {
			continue
		}
		in := e.SessionID != nil && *e.SessionID == root
		if !in {
			r := roster.LineageRoot(ctx, s.obsStore, e)
			in = r.SessionID != nil && *r.SessionID == root
		}
		if !in {
			continue
		}
		inRoot = true
		if e.Backend == store.BackendInProcess || e.Backend == store.BackendPane {
			return true, true, true
		}
	}
	return false, inRoot, true
}

// hasQueuedMail reports whether name has undelivered mail in root.
func (s *Server) hasQueuedMail(ctx context.Context, root, name string) bool {
	if s.mailboxStore == nil {
		return false
	}
	res, err := s.mailboxStore.Depth(ctx, root, name)
	return err == nil && len(res) > 0 && res[0].Depth > 0
}

// hasUnreadPoke reports whether name has an outstanding poke: the one the
// queue-time suppression uses (wake.UnreadPoke).
func (s *Server) hasUnreadPoke(ctx context.Context, root, name string) bool {
	if s.mailboxStore == nil {
		return false
	}
	res, err := s.mailboxStore.Inspect(ctx, root, name)
	if err != nil || len(res) == 0 {
		return false
	}
	ttl := s.cfg.Mailbox.Wake.PokeTTL
	if ttl <= 0 {
		ttl = wake.DefaultConfig().PokeTTL
	}
	return wake.UnreadPoke(time.Now(), ttl, res[0].LastPokeAt, res[0].LastCheckinAt)
}
