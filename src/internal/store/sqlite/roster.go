package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/bmjdotnet/teamster/internal/store"
)

func (s *Store) CreateRosterEntry(ctx context.Context, entry store.RosterEntry) error {
	entry.TeamName = store.NormalizeTeamName("CreateRosterEntry", derefSession(entry.SessionID), entry.TeamName)
	if entry.RosterID == "" {
		return fmt.Errorf("CreateRosterEntry: roster_id is required")
	}
	now := nowUTC()
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO agent_roster (
			roster_id, session_id, agent_name, host, runtime, model,
			relationship, team_name, bus_team, parent_ref, description, created_at, bound_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		entry.RosterID, nullStr(entry.SessionID), entry.AgentName, entry.Host,
		entry.Runtime, entry.Model, entry.Relationship, entry.TeamName,
		entry.BusTeam, nullStr(entry.ParentRef), store.SanitizeRosterDescription(entry.Description), entry.CreatedAt.UTC(),
		nullTimePtr(entry.BoundAt), now)
	if err != nil {
		return classifySqliteConflict("CreateRosterEntry", err)
	}
	return nil
}

func (s *Store) BindRosterSession(ctx context.Context, rosterID, sessionID string) error {
	if rosterID == "" || sessionID == "" {
		return fmt.Errorf("BindRosterSession: roster_id and session_id are required")
	}
	now := nowUTC()

	var currentSessionID sql.NullString
	err := s.db.QueryRowContext(ctx,
		`SELECT session_id FROM agent_roster WHERE roster_id = ?`, rosterID).Scan(&currentSessionID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return store.NotFound("BindRosterSession", "roster", rosterID)
		}
		return fmt.Errorf("BindRosterSession: %w", err)
	}

	if currentSessionID.Valid {
		if currentSessionID.String == sessionID {
			return nil
		}
		return &store.StoreError{
			Kind:       store.ErrConflict,
			Op:         "BindRosterSession",
			EntityType: "roster",
			EntityID:   rosterID,
		}
	}

	res, err := s.db.ExecContext(ctx,
		`UPDATE agent_roster SET session_id = ?, bound_at = ?, updated_at = ?
		 WHERE roster_id = ? AND session_id IS NULL`,
		sessionID, now, now, rosterID)
	if err != nil {
		return fmt.Errorf("BindRosterSession: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return store.NotFound("BindRosterSession", "roster", rosterID)
	}
	return nil
}

func (s *Store) GetRosterEntry(ctx context.Context, rosterID string) (store.RosterEntry, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT roster_id, session_id, agent_name, host, runtime, model,
		       relationship, team_name, bus_team, parent_ref, agent_id, description, backend, created_at, bound_at, updated_at
		FROM agent_roster WHERE roster_id = ?`, rosterID)
	var e store.RosterEntry
	if err := scanSqliteRosterEntry(row, &e); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return e, store.NotFound("GetRosterEntry", "roster", rosterID)
		}
		return e, fmt.Errorf("GetRosterEntry: %w", err)
	}
	return e, nil
}

func (s *Store) ResolveRosterID(ctx context.Context, sessionID, agentName string) (string, error) {
	var rosterID string
	err := s.db.QueryRowContext(ctx,
		`SELECT roster_id FROM agent_roster WHERE session_id = ? AND agent_name = ?`,
		sessionID, agentName).Scan(&rosterID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", store.NotFound("ResolveRosterID", "roster", sessionID+"/"+agentName)
		}
		return "", fmt.Errorf("ResolveRosterID: %w", err)
	}
	return rosterID, nil
}

func (s *Store) ListRosterEntries(ctx context.Context, filter store.RosterFilter) ([]store.RosterEntry, error) {
	q := `SELECT roster_id, session_id, agent_name, host, runtime, model,
	             relationship, team_name, bus_team, parent_ref, agent_id, description, backend, created_at, bound_at, updated_at
	      FROM agent_roster`
	var where []string
	var args []any

	if filter.SessionID != "" {
		where = append(where, "session_id = ?")
		args = append(args, filter.SessionID)
	}
	if filter.Host != "" {
		where = append(where, "host = ?")
		args = append(args, filter.Host)
	}
	if filter.BusTeam != "" {
		where = append(where, "bus_team = ?")
		args = append(args, filter.BusTeam)
	}
	if filter.Runtime != "" {
		where = append(where, "runtime = ?")
		args = append(args, filter.Runtime)
	}
	if filter.Relationship != "" {
		where = append(where, "relationship = ?")
		args = append(args, filter.Relationship)
	}
	if filter.UpdatedSince != nil {
		where = append(where, "updated_at >= ?")
		args = append(args, filter.UpdatedSince.UTC())
	}
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += " ORDER BY created_at DESC"

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("ListRosterEntries: %w", err)
	}
	defer rows.Close()

	var result []store.RosterEntry
	for rows.Next() {
		var e store.RosterEntry
		if err := scanSqliteRosterEntry(rows, &e); err != nil {
			return nil, fmt.Errorf("ListRosterEntries scan: %w", err)
		}
		result = append(result, e)
	}
	return result, rows.Err()
}

// SweepStaleRoster deletes roster entries whose updated_at is older than
// cutoff. Mirrors the mysql backend's SweepStaleRoster.
func (s *Store) SweepStaleRoster(ctx context.Context, cutoff time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, `
		DELETE FROM agent_roster
		WHERE updated_at < ?
		  AND session_id IS NOT NULL
		  AND NOT EXISTS (
		      SELECT 1 FROM sessions s
		      WHERE s.session_id = agent_roster.session_id
		        AND s.agent_name = agent_roster.agent_name
		        AND s.status <> 'closed')`,
		cutoff.UTC())
	if err != nil {
		return 0, fmt.Errorf("SweepStaleRoster: %w", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// SetRosterTeamName overwrites only the team_name of one roster row.
func (s *Store) SetRosterTeamName(ctx context.Context, rosterID, teamName string) error {
	if err := store.RejectAutoTeamName("SetRosterTeamName", teamName); err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE agent_roster SET team_name = ?, updated_at = ? WHERE roster_id = ?`,
		teamName, nowUTC(), rosterID)
	if err != nil {
		return fmt.Errorf("SetRosterTeamName: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return store.NotFound("SetRosterTeamName", "roster", rosterID)
	}
	return nil
}

// TouchRoster advances updated_at for the roster row keyed (sessionID,
// agentName). See store.RosterStore.TouchRoster.
func (s *Store) TouchRoster(ctx context.Context, sessionID, agentName string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE agent_roster SET updated_at = ? WHERE session_id = ? AND agent_name = ?`,
		nowUTC(), sessionID, agentName)
	if err != nil {
		return fmt.Errorf("TouchRoster: %w", err)
	}
	return nil
}

// SetRosterModel records model on the roster row for (sessionID, agentName)
// under the same guard as UpsertRosterEntry. See store.RosterStore.SetRosterModel.
func (s *Store) SetRosterModel(ctx context.Context, sessionID, agentName, model string) error {
	if model == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE agent_roster SET model = ?, updated_at = ?
		 WHERE session_id = ? AND agent_name = ? AND model <> ?
		   AND NOT (instr(model, '-') > 0 AND instr(?, '-') = 0)`,
		model, nowUTC(), sessionID, agentName, model, model)
	if err != nil {
		return fmt.Errorf("SetRosterModel: %w", err)
	}
	return nil
}

func (s *Store) UpsertRosterEntry(ctx context.Context, entry store.RosterEntry) error {
	entry.TeamName = store.NormalizeTeamName("UpsertRosterEntry", derefSession(entry.SessionID), entry.TeamName)
	if entry.RosterID == "" {
		return fmt.Errorf("UpsertRosterEntry: roster_id is required")
	}
	// team_name only overwrites on a non-blank incoming value — see the
	// identical comment in the mysql backend's UpsertRosterEntry (GitHub #15).
	now := nowUTC()
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO agent_roster (
			roster_id, session_id, agent_name, host, runtime, model,
			relationship, team_name, bus_team, parent_ref, agent_id, description, backend, created_at, bound_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(session_id, agent_name) DO UPDATE SET
			host = excluded.host,
			runtime = CASE WHEN runtime = 'codex' THEN runtime ELSE excluded.runtime END,
			model = CASE
				WHEN excluded.model = '' THEN model
				WHEN instr(model, '-') > 0 AND instr(excluded.model, '-') = 0 THEN model
				ELSE excluded.model END,
			relationship = excluded.relationship,
			team_name = COALESCE(NULLIF(excluded.team_name, ''), team_name),
			bus_team = excluded.bus_team,
			parent_ref = COALESCE(NULLIF(excluded.parent_ref, ''), parent_ref),
			agent_id = COALESCE(NULLIF(excluded.agent_id, ''), agent_id),
			description = COALESCE(NULLIF(excluded.description, ''), description),
			backend = COALESCE(NULLIF(excluded.backend, ''), backend),
			updated_at = excluded.updated_at`,
		entry.RosterID, nullStr(entry.SessionID), entry.AgentName, entry.Host,
		entry.Runtime, entry.Model, entry.Relationship, entry.TeamName,
		entry.BusTeam, nullStr(entry.ParentRef), entry.AgentID, store.SanitizeRosterDescription(entry.Description), entry.Backend, entry.CreatedAt.UTC(),
		nullTimePtr(entry.BoundAt), now)
	if err != nil {
		return fmt.Errorf("UpsertRosterEntry: %w", err)
	}
	return nil
}

// SetRosterDescription overwrites only the description of one roster row.
func (s *Store) SetRosterDescription(ctx context.Context, rosterID, description string) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE agent_roster SET description = ?, updated_at = ? WHERE roster_id = ?`,
		store.SanitizeRosterDescription(description), nowUTC(), rosterID)
	if err != nil {
		return fmt.Errorf("SetRosterDescription: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return store.NotFound("SetRosterDescription", "roster", rosterID)
	}
	return nil
}

// ClaimRosterAgentID atomically stamps agentID onto a roster row that has none
// yet. claimed is false when the row already carries an agent_id (including
// this one), so exactly one of several racing claimants wins.
func (s *Store) ClaimRosterAgentID(ctx context.Context, rosterID, agentID string) (bool, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE agent_roster SET agent_id = ?, updated_at = ? WHERE roster_id = ? AND agent_id = ''`,
		agentID, time.Now().UTC(), rosterID)
	if err != nil {
		return false, fmt.Errorf("ClaimRosterAgentID: %w", err)
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// ResolveByAgentID maps CC's per-instance agent_id back to the roster's
// registered agent_name — see the identical comment on the mysql backend.
func (s *Store) ResolveByAgentID(ctx context.Context, sessionID, agentID string) (string, error) {
	var name string
	err := s.db.QueryRowContext(ctx,
		`SELECT agent_name FROM agent_roster WHERE session_id = ? AND agent_id = ? ORDER BY created_at, roster_id LIMIT 1`,
		sessionID, agentID).Scan(&name)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", store.NotFound("ResolveByAgentID", "roster", sessionID+"/"+agentID)
		}
		return "", fmt.Errorf("ResolveByAgentID: %w", err)
	}
	return name, nil
}

func (s *Store) CreateToken(ctx context.Context, token store.AgentToken) error {
	if token.TokenHash == "" || token.RosterID == "" {
		return fmt.Errorf("CreateToken: token_hash and roster_id are required")
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO agent_tokens (token_hash, roster_id, issued_at, expires_at, revoked_at, last_used_at)
		VALUES (?, ?, ?, ?, ?, ?)`,
		token.TokenHash, token.RosterID, token.IssuedAt.UTC(),
		nullTimePtr(token.ExpiresAt), nullTimePtr(token.RevokedAt),
		nullTimePtr(token.LastUsedAt))
	if err != nil {
		return classifySqliteConflict("CreateToken", err)
	}
	return nil
}

func (s *Store) VerifyToken(ctx context.Context, tokenHash string) (store.AgentToken, store.RosterEntry, error) {
	var tok store.AgentToken
	var entry store.RosterEntry
	var expiresAt, revokedAt, lastUsedAt sql.NullTime
	var boundAt sql.NullTime
	var sessionID, parentRef sql.NullString

	err := s.db.QueryRowContext(ctx, `
		SELECT t.token_hash, t.roster_id, t.issued_at, t.expires_at, t.revoked_at, t.last_used_at,
		       r.roster_id, r.session_id, r.agent_name, r.host, r.runtime, r.model,
		       r.relationship, r.team_name, r.bus_team, r.parent_ref, r.created_at, r.bound_at, r.updated_at
		FROM agent_tokens t
		JOIN agent_roster r ON r.roster_id = t.roster_id
		WHERE t.token_hash = ?`, tokenHash).Scan(
		&tok.TokenHash, &tok.RosterID, &tok.IssuedAt, &expiresAt, &revokedAt, &lastUsedAt,
		&entry.RosterID, &sessionID, &entry.AgentName, &entry.Host, &entry.Runtime,
		&entry.Model, &entry.Relationship, &entry.TeamName, &entry.BusTeam,
		&parentRef, &entry.CreatedAt, &boundAt, &entry.UpdatedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return tok, entry, store.NotFound("VerifyToken", "token", tokenHash)
		}
		return tok, entry, fmt.Errorf("VerifyToken: %w", err)
	}
	if expiresAt.Valid {
		tok.ExpiresAt = &expiresAt.Time
	}
	if revokedAt.Valid {
		tok.RevokedAt = &revokedAt.Time
	}
	if lastUsedAt.Valid {
		tok.LastUsedAt = &lastUsedAt.Time
	}
	if sessionID.Valid {
		entry.SessionID = &sessionID.String
	}
	if parentRef.Valid {
		entry.ParentRef = &parentRef.String
	}
	if boundAt.Valid {
		entry.BoundAt = &boundAt.Time
	}
	return tok, entry, nil
}

func (s *Store) RevokeToken(ctx context.Context, rosterID string) error {
	now := nowUTC()
	_, err := s.db.ExecContext(ctx,
		`UPDATE agent_tokens SET revoked_at = ? WHERE roster_id = ? AND revoked_at IS NULL`,
		now, rosterID)
	if err != nil {
		return fmt.Errorf("RevokeToken: %w", err)
	}
	return nil
}

func (s *Store) RevokeTokenCascade(ctx context.Context, rosterID string) (int64, error) {
	now := nowUTC()
	var total int64

	ids := []string{rosterID}
	for len(ids) > 0 {
		placeholders := make([]string, len(ids))
		revokeArgs := make([]any, 0, len(ids)+1)
		revokeArgs = append(revokeArgs, now)
		for i, id := range ids {
			placeholders[i] = "?"
			revokeArgs = append(revokeArgs, id)
		}
		inClause := strings.Join(placeholders, ",")

		res, err := s.db.ExecContext(ctx,
			`UPDATE agent_tokens SET revoked_at = ?
			 WHERE roster_id IN (`+inClause+`) AND revoked_at IS NULL`,
			revokeArgs...)
		if err != nil {
			return total, fmt.Errorf("RevokeTokenCascade: %w", err)
		}
		n, _ := res.RowsAffected()
		total += n

		childArgs := make([]any, len(ids))
		for i, id := range ids {
			childArgs[i] = id
		}
		rows, err := s.db.QueryContext(ctx,
			`SELECT roster_id FROM agent_roster WHERE parent_ref IN (`+inClause+`)`,
			childArgs...)
		if err != nil {
			return total, fmt.Errorf("RevokeTokenCascade children: %w", err)
		}
		ids = ids[:0]
		for rows.Next() {
			var childID string
			if err := rows.Scan(&childID); err != nil {
				rows.Close()
				return total, fmt.Errorf("RevokeTokenCascade scan: %w", err)
			}
			ids = append(ids, childID)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return total, fmt.Errorf("RevokeTokenCascade rows: %w", err)
		}
	}
	return total, nil
}

func (s *Store) TouchTokenLastUsed(ctx context.Context, tokenHash string) error {
	now := nowUTC()
	_, err := s.db.ExecContext(ctx,
		`UPDATE agent_tokens SET last_used_at = ? WHERE token_hash = ?`,
		now, tokenHash)
	if err != nil {
		return fmt.Errorf("TouchTokenLastUsed: %w", err)
	}
	return nil
}

// --- helpers ---

func nullStr(s *string) any {
	if s == nil {
		return nil
	}
	return *s
}

func nullTimePtr(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.UTC()
}

type sqliteRosterScanner interface {
	Scan(dest ...any) error
}

func scanSqliteRosterEntry(row sqliteRosterScanner, e *store.RosterEntry) error {
	var sessionID, parentRef sql.NullString
	var boundAt sql.NullTime
	err := row.Scan(
		&e.RosterID, &sessionID, &e.AgentName, &e.Host, &e.Runtime, &e.Model,
		&e.Relationship, &e.TeamName, &e.BusTeam, &parentRef, &e.AgentID, &e.Description, &e.Backend, &e.CreatedAt, &boundAt, &e.UpdatedAt)
	if err != nil {
		return err
	}
	if sessionID.Valid {
		e.SessionID = &sessionID.String
	}
	if parentRef.Valid {
		e.ParentRef = &parentRef.String
	}
	if boundAt.Valid {
		e.BoundAt = &boundAt.Time
	}
	return nil
}

func classifySqliteConflict(op string, err error) error {
	if err == nil {
		return nil
	}
	errStr := err.Error()
	if strings.Contains(errStr, "UNIQUE constraint failed") ||
		strings.Contains(errStr, "constraint failed") {
		return store.Conflict(op, err)
	}
	return fmt.Errorf("%s: %w", op, err)
}

func derefSession(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// AdoptRosterAgentName: see store.RosterStore.AdoptRosterAgentName.
func (s *Store) AdoptRosterAgentName(ctx context.Context, sessionID, fromName, toName, agentID string) (bool, error) {
	if sessionID == "" || agentID == "" || fromName == toName {
		return false, fmt.Errorf("AdoptRosterAgentName: session, agent_id and distinct names are required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("AdoptRosterAgentName: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck
	var owner string
	if err := tx.QueryRowContext(ctx,
		`SELECT agent_id FROM agent_roster WHERE session_id = ? AND agent_name = ?`,
		sessionID, fromName).Scan(&owner); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, store.NotFound("AdoptRosterAgentName", "roster", sessionID+"/"+fromName)
		}
		return false, fmt.Errorf("AdoptRosterAgentName: %w", err)
	}
	if owner != agentID {
		return false, store.NotFound("AdoptRosterAgentName", "roster", sessionID+"/"+fromName)
	}
	var one int
	err = tx.QueryRowContext(ctx,
		`SELECT 1 FROM agent_roster WHERE session_id = ? AND agent_name = ?`,
		sessionID, toName).Scan(&one)
	exists := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("AdoptRosterAgentName: %w", err)
	}
	now := nowUTC()
	if exists {
		if _, err := tx.ExecContext(ctx,
			`UPDATE agent_roster SET agent_id = '', updated_at = ? WHERE session_id = ? AND agent_name = ?`,
			now, sessionID, fromName); err != nil {
			return false, fmt.Errorf("AdoptRosterAgentName: %w", err)
		}
		var ledger int
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM token_ledger WHERE session_id = ? AND agent_name = ?`,
			sessionID, fromName).Scan(&ledger); err != nil {
			return false, fmt.Errorf("AdoptRosterAgentName: %w", err)
		}
		if ledger == 0 {
			for _, q := range []string{
				`DELETE FROM sessions WHERE session_id = ? AND agent_name = ?`,
				`DELETE FROM agent_roster WHERE session_id = ? AND agent_name = ?`,
			} {
				if _, err := tx.ExecContext(ctx, q, sessionID, fromName); err != nil {
					return false, fmt.Errorf("AdoptRosterAgentName: %w", err)
				}
			}
		}
		return false, tx.Commit()
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE agent_roster SET agent_name = ?, updated_at = ? WHERE session_id = ? AND agent_name = ?`,
		toName, now, sessionID, fromName); err != nil {
		return false, fmt.Errorf("AdoptRosterAgentName: %w", err)
	}
	var sess int
	serr := tx.QueryRowContext(ctx,
		`SELECT 1 FROM sessions WHERE session_id = ? AND agent_name = ?`, sessionID, toName).Scan(&sess)
	if errors.Is(serr, sql.ErrNoRows) {
		if _, err := tx.ExecContext(ctx,
			`UPDATE sessions SET agent_name = ? WHERE session_id = ? AND agent_name = ?`,
			toName, sessionID, fromName); err != nil {
			return false, fmt.Errorf("AdoptRosterAgentName: %w", err)
		}
	} else if serr != nil {
		return false, fmt.Errorf("AdoptRosterAgentName: %w", serr)
	}
	return true, tx.Commit()
}
