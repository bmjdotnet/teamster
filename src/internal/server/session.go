package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/bmjdotnet/teamster/internal/roster"
	"github.com/bmjdotnet/teamster/internal/store"
)

// SessionRow is the wire shape POSTed to /session: a Codex (or future
// non-hook-driven runtime) sessions-row upsert. Field set mirrors what the
// codex-scraper tailer's upsertCodexSession already builds locally — no WMS
// pointer fields (team/project/goal/task/workitem/focus), since those are
// owned by the hook/MCP-driven path this endpoint does not touch.
type SessionRow struct {
	SessionID    string `json:"session_id"`
	AgentName    string `json:"agent_name"`
	Host         string `json:"host"`
	Username     string `json:"username"`
	Runtime      string `json:"runtime"`
	Cwd          string `json:"cwd"`
	Model        string `json:"model"`
	Originator   string `json:"originator"`
	CliVersion   string `json:"cli_version"`
	Relationship string `json:"relationship,omitempty"`
	BusTeam      string `json:"bus_team,omitempty"`
	AgentID      string `json:"agent_id,omitempty"`
}

// handleSession accepts POST /session with a SessionRow JSON body and upserts
// it via store.UpsertSession — the same call the codex-scraper tailer made
// directly before this endpoint existed (see docs/specs/CODEX-INSTALL.md,
// "Migration path for later"). Synchronous and unbatched, unlike /telemetry:
// session upserts are one per poll (not one per token_count event), so there
// is no need for the queue/fallback-spool machinery telemetry rows need.
//
// Validation is single-sourced: this handler does not re-declare "SessionID
// is required" — store.ValidateSession is the one place that rule lives, and
// UpsertSession's own backend implementations call the identical function, so
// an HTTP caller and a direct-store caller are held to exactly the same bar.
//
// Telemetry-quiet by construction: this only calls s.obsStore.UpsertSession,
// never touching s.logFile/s.bus/s.wmsEng — no feed event or SSE publish
// results from a routine session upsert (matching the existing direct
// s.obsStore.UpsertSession call in the Stop handler, which is equally quiet).
func (s *Server) handleSession(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, maxBodySize))
	if err != nil {
		http.Error(w, "read error", http.StatusBadRequest)
		return
	}

	var row SessionRow
	if err := json.Unmarshal(body, &row); err != nil {
		http.Error(w, "invalid json", http.StatusBadRequest)
		return
	}

	sess := store.Session{
		SessionID:  row.SessionID,
		AgentName:  row.AgentName,
		Host:       row.Host,
		Username:   row.Username,
		Status:     store.SessionStatusActive,
		Runtime:    row.Runtime,
		Cwd:        row.Cwd,
		Model:      row.Model,
		Originator: row.Originator,
		CliVersion: row.CliVersion,
	}

	if err := store.ValidateSession(sess); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	if s.obsStore == nil {
		http.Error(w, "session store not available", http.StatusServiceUnavailable)
		return
	}

	ctx := context.Background()
	if sess.Runtime == "codex" && row.AgentID != "" && row.AgentName != "" {
		s.adoptHookRoleRow(ctx, row)
	}
	if err := s.obsStore.UpsertSession(ctx, sess); err != nil {
		http.Error(w, "session upsert failed", http.StatusInternalServerError)
		return
	}

	// Paired roster upsert: Codex sessions get a roster entry too.
	// Relationship defaults to "lead" for a bare Codex session; the caller
	// can override via the new Relationship field.
	rel := row.Relationship
	if rel == "" {
		rel = "lead"
	}
	now := time.Now().UTC()
	boundAt := now
	rosterEntry := store.RosterEntry{
		RosterID:     roster.GenerateRosterID(),
		SessionID:    &row.SessionID,
		AgentName:    row.AgentName,
		Host:         row.Host,
		Runtime:      row.Runtime,
		Model:        row.Model,
		Relationship: rel,
		BusTeam:      row.BusTeam,
		AgentID:      row.AgentID,
		CreatedAt:    now,
		BoundAt:      &boundAt,
	}
	// A subagent thread nests under its root thread's roster row (the one with
	// agent_name ""), mirroring dispatchObservability's parent_ref resolution
	// for Claude. A missing parent leaves ParentRef nil; the next upsert heals it.
	if rel == "subagent" && row.AgentName != "" {
		if parentID, err := s.obsStore.ResolveRosterID(ctx, row.SessionID, ""); err == nil && parentID != "" {
			rosterEntry.ParentRef = &parentID
			if parent, err := s.obsStore.GetRosterEntry(ctx, parentID); err == nil {
				rosterEntry.TeamName = parent.TeamName
			} else {
				slog.Warn("session: get parent roster entry", "session", row.SessionID, "parent", parentID, "error", err)
			}
		} else if err != nil && !errors.Is(err, store.ErrNotFound) {
			slog.Warn("session: resolve parent roster", "session", row.SessionID, "error", err)
		} else {
			slog.Debug("session: subagent parent not registered yet", "session", row.SessionID)
		}
	}
	if err := s.upsertRoster(ctx, rosterEntry); err != nil {
		slog.Warn("session: upsert roster entry", "session", row.SessionID, "agent", row.AgentName, "error", err)
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(`{"status":"ok"}`)) //nolint:errcheck
}

// adoptHookRoleRow reconciles a Codex subagent whose hook events registered it
// under its role (agent_type, e.g. @lan_builder) before this /session post
// delivered its nickname. Both rows name one agent_id; ResolveByAgentID orders
// by created_at, so the older role row would otherwise keep naming every later
// hook event. The role row is renamed to the nickname (same roster_id), or, if
// a nickname row already exists, only releases the agent_id. A row owned by a
// different agent_id is never touched (the store checks the id).
func (s *Server) adoptHookRoleRow(ctx context.Context, row SessionRow) {
	old, err := s.obsStore.ResolveByAgentID(ctx, row.SessionID, row.AgentID)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			slog.Warn("session: resolve agent_id for adoption", "session", row.SessionID, "agent_id", row.AgentID, "error", err)
		}
		return
	}
	if old == "" || old == row.AgentName {
		return
	}
	adopted, err := s.obsStore.AdoptRosterAgentName(ctx, row.SessionID, old, row.AgentName, row.AgentID)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			slog.Warn("session: adopt role row", "session", row.SessionID, "from", old, "to", row.AgentName, "error", err)
		}
		return
	}
	slog.Info("session: reconciled hook-created role row", "session", row.SessionID,
		"from", old, "to", row.AgentName, "agent_id", row.AgentID, "renamed", adopted)
	instKey := row.SessionID + "|" + row.AgentID
	s.regMu.Lock()
	if inst, ok := s.instanceRegistry[instKey]; ok && inst.name == old {
		inst.name = row.AgentName
		s.instanceRegistry[instKey] = inst
	}
	s.regMu.Unlock()
	s.agentNameCache.invalidate(instKey)
	s.gaugeRosterIDs.Delete(rosterLinkKey(row.SessionID, old))
	s.lineage.flush()
}
