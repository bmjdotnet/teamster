package server

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"regexp"
	"time"

	mb "github.com/bmjdotnet/teamster/internal/mailbox"
	mcphealth "github.com/bmjdotnet/teamster/internal/mcp/health"
	mcpmailbox "github.com/bmjdotnet/teamster/internal/mcp/mailbox"
	"github.com/bmjdotnet/teamster/internal/roster"
)

// teammateAgentID is the in-process teammate agent_id, a<spawn-name>-<16 hex>.
var teammateAgentID = regexp.MustCompile(`^a(.+)-[0-9a-f]{16}$`)

const healthMailboxLookupTimeout = 2 * time.Second

// healthMailboxName is the mailbox an agent health row's mail lives under.
// An in-process teammate's mailbox is its spawn name, never the de-duplicated
// "-N" roster suffix a respawn gets, and that spawn name is always in its
// agent_id; every other row uses its normalised agent_name. The lead (empty
// name) is the "team-lead" alias.
func healthMailboxName(row map[string]interface{}) string {
	if rel, _ := row["relationship"].(string); rel == "teammate" {
		if id, _ := row["agent_id"].(string); id != "" {
			if m := teammateAgentID.FindStringSubmatch(id); m != nil {
				return mb.NormalizeName(m[1])
			}
		}
	}
	name, _ := row["agent_name"].(string)
	if name = mb.NormalizeName(name); name != "" {
		return name
	}
	return mcpmailbox.LeadName
}

// healthMailboxRoot resolves a health row to its mailbox session root. The
// durable path is the roster row's lineage root (roster_id), which survives a
// hookd restart and idle time; the session-id resolver is the fallback for a
// row with no roster entry. Rows sharing a session id share a root, so the
// result is memoised per session id for this call.
func (s *Server) healthMailboxRoot(row map[string]interface{}, bySession map[string]string) string {
	sid, _ := row["session_id"].(string)
	if r, ok := bySession[sid]; ok {
		return r
	}
	root := ""
	if rid, _ := row["roster_id"].(string); rid != "" && s.obsStore != nil {
		ctx, cancel := context.WithTimeout(context.Background(), healthMailboxLookupTimeout)
		if e, err := s.obsStore.GetRosterEntry(ctx, rid); err == nil {
			if r := roster.LineageRoot(ctx, s.obsStore, e); r.SessionID != nil {
				root = *r.SessionID
			}
		}
		cancel()
	}
	if root == "" {
		root = s.mailboxSessionRoot(sid)
	}
	bySession[sid] = root
	return root
}

// withMailboxDepth adds mailbox_depth (undelivered mail count) and
// mailbox_has_stop (a STOP is among it) to every row of a health_listAgents
// payload. The depth comes from the mailbox store's own Depth read, once per
// session root, so two teams that share an agent name never cross-count. If a
// root's Depth read fails, its rows get neither field (unknown, not zero). With
// no mailbox store, or on any decode failure, the payload is returned unchanged.
func (s *Server) withMailboxDepth(payload []byte) []byte {
	if s.mailboxStore == nil {
		return payload
	}
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.UseNumber()
	var rows []map[string]interface{}
	if err := dec.Decode(&rows); err != nil || len(rows) == 0 {
		return payload
	}

	bySession := map[string]string{}
	byRoot := map[string]map[string]mb.DepthResult{}
	failed := map[string]bool{}
	for _, row := range rows {
		root := s.healthMailboxRoot(row, bySession)
		if root == "" || failed[root] {
			continue
		}
		depths, ok := byRoot[root]
		if !ok {
			ctx, cancel := context.WithTimeout(context.Background(), healthMailboxLookupTimeout)
			ds, err := s.mailboxStore.Depth(ctx, root, "")
			cancel()
			if err != nil {
				slog.Warn("health mailbox depth", "root", root, "error", err)
				failed[root] = true
				continue
			}
			depths = map[string]mb.DepthResult{}
			for _, d := range ds {
				depths[d.Agent] = d
			}
			byRoot[root] = depths
		}
		d := depths[healthMailboxName(row)]
		row["mailbox_depth"] = d.Depth
		row["mailbox_has_stop"] = d.HasStop
	}
	out, err := json.Marshal(rows)
	if err != nil {
		return payload
	}
	return out
}

// healthMailItem is one pending mail in the ctop mail view. Body is nil when
// withheld (non-hub-local caller) or purged.
type healthMailItem struct {
	ID           int64   `json:"id"`
	From         string  `json:"from"`
	At           string  `json:"at"`
	AgeS         int64   `json:"age_s"`
	Class        string  `json:"class"`
	WuID         *string `json:"wu_id,omitempty"`
	Body         *string `json:"body"`
	BodyBytes    int     `json:"body_bytes"`
	BodyWithheld bool    `json:"body_withheld"`
	Purged       bool    `json:"purged"`
}

// handleHealthAgentMailAPI serves GET /health/api/agents/{roster_id}/mail: the
// agent's undelivered mail, oldest first. It is strictly a peek: it reads
// through MailboxStore.History and never checks in, so nothing is marked
// delivered. Bodies are private to the agent and the lead, so they are served
// only to a hub-local caller; anyone else gets the rows with body_withheld.
// Bodies are never logged.
func (s *Server) handleHealthAgentMailAPI(w http.ResponseWriter, r *http.Request) {
	if s.gaugeStore == nil || s.obsStore == nil || s.mailboxStore == nil {
		http.Error(w, `{"error":"mailbox unavailable"}`, http.StatusServiceUnavailable)
		return
	}
	args := map[string]interface{}{"roster_id": r.PathValue("roster_id")}
	payload, cerr := mcphealth.DashboardJSON(s.obsStore, s.gaugeStore, s.turnStates.IsProcessing, "health_getAgentSnapshot", args)
	if cerr != nil {
		writeHealthAPIError(w, cerr)
		return
	}
	var row map[string]interface{}
	if err := json.Unmarshal(payload, &row); err != nil {
		http.Error(w, `{"error":"bad snapshot"}`, http.StatusInternalServerError)
		return
	}
	root := s.healthMailboxRoot(row, map[string]string{})
	name := healthMailboxName(row)

	ctx, cancel := context.WithTimeout(r.Context(), healthMailboxLookupTimeout)
	defer cancel()
	hist, err := s.mailboxStore.History(ctx, root, name, nil)
	if err != nil {
		slog.Warn("health mailbox history", "root", root, "agent", name, "error", err)
		http.Error(w, `{"error":"mailbox read failed"}`, http.StatusInternalServerError)
		return
	}

	withBody := s.peerIsHubLocal(r)
	items := []healthMailItem{}
	hasStop := false
	for _, it := range hist.Mail {
		if it.DeliveredAt != nil {
			continue
		}
		mi := healthMailItem{
			ID:        it.ID,
			From:      it.From,
			At:        it.At.UTC().Format(time.RFC3339Nano),
			AgeS:      it.AgeS,
			Class:     it.Class,
			WuID:      it.WuID,
			BodyBytes: it.BodyBytes,
			Purged:    it.Purged,
		}
		if it.Class == mb.ClassStop {
			hasStop = true
		}
		if withBody && !it.Purged {
			b := it.Body
			mi.Body = &b
		} else if !withBody {
			mi.BodyWithheld = true
		}
		items = append(items, mi)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(map[string]interface{}{ //nolint:errcheck
		"agent":    name,
		"depth":    len(items),
		"has_stop": hasStop,
		"mail":     items,
	})
}
