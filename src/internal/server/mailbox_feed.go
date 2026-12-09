package server

import (
	"context"
	"strings"

	"github.com/bmjdotnet/teamster/internal/hook"
)

// canonicalMailboxEmitter renames a MailboxEvent's emitter from its mailbox
// address (lowercased, "team-lead" for the lead) to the name the caller's own
// hook events carry, so stampLineage finds its roster row and the feed line
// renders, and is grouped, exactly like them. The mailbox package forwards the
// identity hookd injected into the call: the agent_id resolves to the roster
// name (which may be numbered, @store-2); otherwise the injected name is the
// spawn name; otherwise the agent_type; with none of them the caller is the
// lead, whose events carry no name. The host is likewise the caller's, from its
// roster row: the mailbox runs in hookd's process and posts hookd's own host.
func (s *Server) canonicalMailboxEmitter(event hook.HookEvent, data map[string]interface{}) {
	if event.HookEventName != "MailboxEvent" {
		return
	}
	name, hasName := data["mailbox_agent_name"].(string)
	if !hasName {
		return
	}
	id, _ := data["mailbox_agent_id"].(string)
	agentType, _ := data["mailbox_agent_type"].(string)
	resolved := ""
	if id != "" && s.obsStore != nil && event.SessionID != "" {
		ctx, cancel := context.WithTimeout(context.Background(), lineageLookupLimit)
		if n, err := s.obsStore.ResolveByAgentID(ctx, event.SessionID, id); err == nil {
			resolved = n
		}
		cancel()
	}
	if resolved == "" && name != "" {
		resolved = agentNameFor(strings.TrimPrefix(name, "@"))
	}
	if resolved == "" {
		resolved = agentNameFor(agentType)
	}
	data["_agent_name"] = resolved
	if s.obsStore == nil || event.SessionID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), lineageLookupLimit)
	defer cancel()
	if rid, err := s.obsStore.ResolveRosterID(ctx, event.SessionID, resolved); err == nil {
		if e, err := s.obsStore.GetRosterEntry(ctx, rid); err == nil && e.Host != "" {
			data["_host"] = e.Host
		}
	}
}
