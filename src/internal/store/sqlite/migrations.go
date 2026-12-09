package sqlite

import "github.com/bmjdotnet/teamster/internal/store"

// migrations is the SQLite-dialect migration list. It mirrors
// internal/store/mysql/migrations.go's (Version, Name) pairs through v60. Mysql
// v61 (gauge-session-total-cost) has no SQLite step, so from mysql v62 upward
// the same named migration carries a SQLite number one lower (outcome-closure
// is mysql v80, SQLite v79). The gaps at v2, v22 and v24 are shared.
// highestKnownVersion() is derived from this list; do not hard-code it. A
// "seed at an older version, then run forward" test can use the same v44 cut
// point the mysql conformance_dim5 test uses.
//
// Strategy (deliberately simpler than replaying every version of ALTERs
// verbatim — see 03-architecture/04-migrations.md's Invariant 1, which binds
// a backend with DEPLOYED history to byte-for-byte replay; this backend has
// never been deployed, so that invariant does not apply here):
//
//  1. At the version where mysql FIRST creates a table this backend needs,
//     emit ONE "CREATE TABLE IF NOT EXISTS" carrying the table's COMPLETE
//     HEAD column set — not just the columns mysql had at that first
//     version — plus every index that table will ever have, expressed as
//     separate CREATE INDEX/CREATE UNIQUE INDEX statements (SQLite has no
//     inline INDEX(...) clause).
//  2. Every LATER version where mysql did "ALTER TABLE ADD COLUMN" (or
//     widened a column, or added an index) on a table already front-loaded
//     here becomes an EMPTY step {Version, Name} — a legitimate no-op since
//     the column/index already exists.
//  3. DATA-mutating steps (INSERT/UPDATE/DELETE seed rows, tag-vocabulary
//     backfills, etc.) are NOT no-ops — they are replayed at their ORIGINAL
//     version number, translated to SQLite dialect, because front-loading a
//     table's CREATE only gives it an empty shape; the seed rows a live
//     install accumulates over the whole history must still be inserted for this
//     backend's tags/transition_rules tables to reach the same catalog a
//     fresh mysql install has.
//  4. The 3 Func steps in mysql (backfillV1ToV3 @16, backfillWmsIntervals
//     @23, mergeProjectToProduct @27) migrate LEGACY DATA from an
//     old-shaped table into a new one. On mysql itself these are no-ops on a
//     genuinely fresh install (the v1 tables / wms_event_records /
//     agent_focus_intervals are empty until an operator or a running system
//     populates them) — EXCEPT mergeProjectToProduct, whose input (a
//     tag_key='project' row) is itself produced by this same migration
//     history's OWN v14 seed step, not by "legacy data". Rather than
//     replay-then-immediately-merge-away a transient tag_key, this file
//     simply never seeds 'project' at v14 (see that step's comment) — so
//     mergeProjectToProduct has nothing to do here either, and all 3 Func
//     steps are legitimately empty. This is the one judgment call in this
//     file that changes an intermediate value from what mysql's DML
//     literally does; the converged HEAD STATE (only 'product' survives) is
//     identical either way.
//  5. Steps that are pure MySQL admin/ops with no schema meaning here
//     (CREATE EVENT retention jobs) are no-ops.
//  6. Two reporting-layer VIEWs mysql defines (cost_facts @29,
//     entity_tags_resolved @29/41) are NOT created here — see the v29/v41
//     step comments and this package's migrations_test.go doc comment for
//     why, and what a future SQLite ReportingStore/AllocationStore
//     implementer should know.
//
// Dialect notes (applied throughout): VARCHAR(n)/TEXT -> TEXT (no length
// limit in SQLite); BIGINT ... AUTO_INCREMENT PRIMARY KEY -> INTEGER PRIMARY
// KEY (SQLite's ROWID alias — only the bare spelling "INTEGER PRIMARY KEY"
// triggers the alias, so id columns always use exactly that, never BIGINT);
// ENUM(...) -> TEXT with an optional CHECK; DATETIME(6)/DATETIME -> DATETIME
// (decltype sniffing on this driver auto-converts DATETIME/DATE-declared
// columns to time.Time on Scan — see store.go's New doc comment — so DATE
// stays DATE, not TEXT); ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 -> dropped;
// TINYINT(1) -> INTEGER (Go bool binds/scans transparently against INTEGER
// on both backends); DECIMAL(p,s) -> REAL (SQLite has no fixed-point decimal
// type; every Go-side consumer of these columns already uses float64 —
// store.TelemetryRow.CostUSD, store.Interval.CostUSD, etc. — so there is no
// Go-side precision loss, but SQL-side arithmetic becomes floating point
// rather than exact decimal; flagged in this package's outstanding-risks
// notes for whoever writes the SQLite AllocationStore/ReportingStore
// aggregation queries). Inline "INDEX name (cols)" / "UNIQUE KEY name
// (cols)" -> separate named "CREATE [UNIQUE] INDEX IF NOT EXISTS" statements
// (checked for cross-table name collisions against the full mysql index
// namespace — none exist, so every index keeps its mysql name for parity).
var migrations = []store.Migration{
	{
		// wms-core: mysql's v1 creates the v1 entity tables (projects, goals,
		// tasks, work_items, work_dependencies). Confirmed genuinely dead: a
		// repo-wide grep for FROM/INTO of any of these five table names
		// outside internal/store/mysql/migrations.go and its own tests turns
		// up nothing — no production Go code reads or writes them (v17
		// archives them under archived_v1_* on mysql; v16's backfill fans
		// them out into Outcomes/WorkUnits; neither has any legacy state to
		// migrate on a backend with no deployed history). Not created here.
		Version: 1,
		Name:    "wms-core",
	},
	{
		// sessions-activity: both tables are alive (store.SessionStore /
		// store.ActivityStore). Front-loaded with their full head shape:
		// sessions gains `username` at mysql v34, folded in here. runtime/cwd/
		// model/originator/cli_version added at mysql v51 (codex-support) are
		// also folded in here. parent_session_id/parent_agent_name/relationship/
		// bus_team added at mysql v52 (muster-sessions-columns) folded in here.
		Version: 3,
		Name:    "sessions-activity",
		SQL: []string{
			`CREATE TABLE IF NOT EXISTS sessions (
				session_id  TEXT NOT NULL,
				agent_name  TEXT NOT NULL DEFAULT '',
				host        TEXT NOT NULL DEFAULT '',
				team_name   TEXT NOT NULL DEFAULT '',
				project_id  TEXT NOT NULL DEFAULT '',
				goal_id     TEXT NOT NULL DEFAULT '',
				task_id     TEXT NOT NULL DEFAULT '',
				workitem_id TEXT NOT NULL DEFAULT '',
				focus       TEXT NOT NULL DEFAULT '',
				username    TEXT NOT NULL DEFAULT '',
				first_seen  DATETIME NOT NULL,
				last_seen   DATETIME NOT NULL,
				status      TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active','idle','closed')),
				runtime     TEXT NOT NULL DEFAULT 'claude_code',
				cwd         TEXT NOT NULL DEFAULT '',
				model       TEXT NOT NULL DEFAULT '',
				originator  TEXT NOT NULL DEFAULT '',
				cli_version TEXT NOT NULL DEFAULT '',
				parent_session_id TEXT NOT NULL DEFAULT '',
				parent_agent_name TEXT NOT NULL DEFAULT '',
				relationship      TEXT NOT NULL DEFAULT '',
				bus_team           TEXT NOT NULL DEFAULT '',
				PRIMARY KEY (session_id, agent_name)
			)`,
			`CREATE INDEX IF NOT EXISTS idx_sessions_host ON sessions(host)`,
			`CREATE INDEX IF NOT EXISTS idx_sessions_team ON sessions(team_name)`,
			`CREATE INDEX IF NOT EXISTS idx_sessions_last_seen ON sessions(last_seen)`,
			`CREATE TABLE IF NOT EXISTS activity_events (
				id          INTEGER PRIMARY KEY,
				session_id  TEXT NOT NULL,
				agent_name  TEXT NOT NULL DEFAULT '',
				host        TEXT NOT NULL DEFAULT '',
				tag         TEXT NOT NULL,
				display     TEXT NOT NULL,
				focus       TEXT NOT NULL DEFAULT '',
				timestamp   DATETIME NOT NULL,
				CONSTRAINT fk_activity_session FOREIGN KEY (session_id, agent_name)
					REFERENCES sessions(session_id, agent_name) ON DELETE CASCADE
			)`,
			`CREATE INDEX IF NOT EXISTS idx_activity_pair_time ON activity_events(session_id, agent_name, timestamp)`,
			`CREATE INDEX IF NOT EXISTS idx_activity_time ON activity_events(timestamp)`,
		},
	},
	{
		// transition-rules: alive (Store.RoleAllowed); columns never change
		// across mysql's history.
		Version: 4,
		Name:    "transition-rules",
		SQL: []string{
			`CREATE TABLE IF NOT EXISTS transition_rules (
				entity_type   TEXT NOT NULL,
				old_status    TEXT NOT NULL,
				new_status    TEXT NOT NULL,
				required_role TEXT NOT NULL DEFAULT '*',
				PRIMARY KEY (entity_type, old_status, new_status, required_role)
			)`,
		},
	},
	{
		// wms-journal: alive (Store.GetJournalEntries/WriteJournalEntry,
		// wms.JournalObserver). NOTE the one deliberate exception to "no DDL
		// DEFAULT clauses on timestamps": mysql's WriteJournalEntry does NOT
		// supply created_at in its INSERT — it relies on the column's
		// DEFAULT CURRENT_TIMESTAMP (confirmed in the golden schema fixture:
		// wms_journal.created_at has extra=DEFAULT_GENERATED). SQLite
		// supports the same DEFAULT CURRENT_TIMESTAMP keyword, producing a
		// "YYYY-MM-DD HH:MM:SS" UTC string this driver's DATETIME decltype
		// sniffing parses back into time.Time on Scan — so the SQLite
		// backend's WriteJournalEntry can mirror mysql's insert (omit
		// created_at) with the same effect. Flagged for the CRUD
		// implementer in this package's report.
		Version: 5,
		Name:    "wms-journal",
		SQL: []string{
			`CREATE TABLE IF NOT EXISTS wms_journal (
				id           INTEGER PRIMARY KEY,
				entity_type  TEXT NOT NULL,
				entity_id    TEXT NOT NULL,
				field        TEXT NOT NULL,
				old_value    TEXT,
				new_value    TEXT,
				agent_id     TEXT,
				host         TEXT,
				session_id   TEXT,
				notes        TEXT,
				created_at   DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
			)`,
			`CREATE INDEX IF NOT EXISTS idx_entity ON wms_journal(entity_type, entity_id)`,
		},
	},
	{
		// cost-columns: ALTERs work_items/tasks — both v1 tables, dead here (never created).
		Version: 6,
		Name:    "cost-columns",
	},
	{
		// plane-sync: creates plane_sync. Confirmed dead — Plane integration
		// was dropped 2026-06-02 (mysql v17 archives it; no live code
		// references it, not even in comments beyond migrations.go/tests).
		// Never created here.
		Version: 7,
		Name:    "plane-sync",
	},
	{
		// plane-sync-project-id: ALTERs the dead plane_sync table.
		Version: 8,
		Name:    "plane-sync-project-id",
	},
	{
		// event-records: creates wms_event_records (kind='state' predecessor
		// of wms_intervals, created at v21 below) and backfills it from the
		// dead v1 entity tables. Entirely superseded by wms_intervals; mysql
		// itself archives this table at v25 and no live code reads it after
		// that. Never created here — a fresh SQLite install goes straight to
		// wms_intervals.
		Version: 9,
		Name:    "event-records",
	},
	{
		// token-ledger: alive (store.TelemetryStore). Front-loaded with the
		// full head shape — the telemetry columns mysql adds at v11
		// (message_id, cache_write_1h/5m, n_text/n_tool_use/n_thinking,
		// total_input, stop_reason, service_tier, speed) and username added
		// at v34 are folded in here.
		// runtime/reasoning_output_tokens added at mysql v51 (codex-support) are also folded in here.
		Version: 10,
		Name:    "token-ledger",
		SQL: []string{
			`CREATE TABLE IF NOT EXISTS token_ledger (
				id                      INTEGER PRIMARY KEY,
				session_id              TEXT NOT NULL,
				message_id              TEXT NOT NULL DEFAULT '',
				agent_name              TEXT NOT NULL DEFAULT '',
				host                    TEXT NOT NULL DEFAULT '',
				username                TEXT NOT NULL DEFAULT '',
				model                   TEXT NOT NULL DEFAULT '',
				input_tokens            INTEGER NOT NULL DEFAULT 0,
				output_tokens           INTEGER NOT NULL DEFAULT 0,
				cache_read_tokens       INTEGER NOT NULL DEFAULT 0,
				cache_write_tokens      INTEGER NOT NULL DEFAULT 0,
				cache_write_1h          INTEGER NOT NULL DEFAULT 0,
				cache_write_5m          INTEGER NOT NULL DEFAULT 0,
				n_text                  INTEGER NOT NULL DEFAULT 0,
				n_tool_use              INTEGER NOT NULL DEFAULT 0,
				n_thinking              INTEGER NOT NULL DEFAULT 0,
				total_input             INTEGER NOT NULL DEFAULT 0,
				stop_reason             TEXT NOT NULL DEFAULT '',
				service_tier            TEXT NOT NULL DEFAULT '',
				speed                   TEXT NOT NULL DEFAULT '',
				cost_usd                REAL NOT NULL DEFAULT 0,
				timestamp               DATETIME NOT NULL,
				runtime                 TEXT NOT NULL DEFAULT 'claude_code',
				reasoning_output_tokens INTEGER NOT NULL DEFAULT 0
			)`,
			`CREATE INDEX IF NOT EXISTS idx_token_session ON token_ledger(session_id)`,
			`CREATE INDEX IF NOT EXISTS idx_token_agent ON token_ledger(agent_name)`,
			`CREATE INDEX IF NOT EXISTS idx_token_model ON token_ledger(model)`,
			`CREATE INDEX IF NOT EXISTS idx_token_time ON token_ledger(timestamp)`,
			`CREATE INDEX IF NOT EXISTS idx_token_agent_time ON token_ledger(agent_name, timestamp)`,
			`CREATE UNIQUE INDEX IF NOT EXISTS uq_message ON token_ledger(message_id)`,
			`CREATE INDEX IF NOT EXISTS idx_token_total_input ON token_ledger(session_id, total_input)`,
		},
	},
	{
		// token-ledger-telemetry: columns/indexes front-loaded at v10 above.
		// mysql's data backfill (`message_id = 'legacy-'||id WHERE message_id
		// = ''`) has no rows to touch on a fresh install. The CREATE EVENT
		// scheduled retention job has no SQLite equivalent (no server-side
		// scheduler) — not replicated; retention is an operator/ops concern
		// for this validation backend, not a migration concern.
		Version: 11,
		Name:    "token-ledger-telemetry",
	},
	{
		// attribution-spine: agent_focus_intervals is dead (superseded by
		// wms_intervals @21, never read outside mysql's own upgrade-path
		// tests) — not created. usage_attribution, tags, entity_tags,
		// cost_rollup, session_reconciliation are all alive and front-loaded
		// with their full head shapes (usage_attribution.method @48 chars
		// per v33; usage_attribution.interval_id per v20; tags gains
		// category/cardinality/retired/required/scope/exclusion_group/
		// auto_extract/interview/facet_source across v14-v49, all folded in;
		// cost_rollup's PK uses bucket_hour per v43's hourly-grain change).
		//
		// The seed tag rows below are DATA, not schema — replayed verbatim
		// (translated INSERT IGNORE -> INSERT OR IGNORE) so this backend's
		// tags catalog converges to the same rows a fresh mysql install
		// has. The 'progress' key seeded here is deleted again at v14 below,
		// exactly mirroring mysql's own seed-then-prune history.
		Version: 12,
		Name:    "attribution-spine",
		SQL: []string{
			`CREATE TABLE IF NOT EXISTS usage_attribution (
				message_id   TEXT NOT NULL,
				entity_type  TEXT NOT NULL DEFAULT '',
				entity_id    TEXT NOT NULL DEFAULT '',
				weight       REAL NOT NULL,
				method       TEXT NOT NULL,
				computed_at  DATETIME NOT NULL,
				interval_id  INTEGER NOT NULL DEFAULT 0,
				PRIMARY KEY (message_id, entity_type, entity_id)
			)`,
			`CREATE INDEX IF NOT EXISTS idx_ua_entity ON usage_attribution(entity_type, entity_id)`,
			`CREATE INDEX IF NOT EXISTS idx_ua_method ON usage_attribution(method)`,
			`CREATE INDEX IF NOT EXISTS idx_ua_interval ON usage_attribution(interval_id)`,
			`CREATE TABLE IF NOT EXISTS tags (
				id              INTEGER PRIMARY KEY,
				tag_key         TEXT NOT NULL,
				tag_value       TEXT NOT NULL,
				is_seed         INTEGER NOT NULL DEFAULT 0,
				description     TEXT NOT NULL DEFAULT '',
				category        TEXT NOT NULL DEFAULT 'context',
				cardinality     TEXT NOT NULL DEFAULT 'multi',
				retired         INTEGER NOT NULL DEFAULT 0,
				required        INTEGER NOT NULL DEFAULT 0,
				scope           TEXT NOT NULL DEFAULT '',
				exclusion_group TEXT NOT NULL DEFAULT '',
				auto_extract    TEXT NOT NULL DEFAULT '',
				interview       TEXT NOT NULL DEFAULT 'propose',
				facet_source    TEXT NOT NULL DEFAULT ''
			)`,
			`CREATE UNIQUE INDEX IF NOT EXISTS uq_tag ON tags(tag_key, tag_value)`,
			`CREATE INDEX IF NOT EXISTS idx_tag_key ON tags(tag_key)`,
			`CREATE TABLE IF NOT EXISTS entity_tags (
				entity_type TEXT NOT NULL,
				entity_id   TEXT NOT NULL,
				tag_id      INTEGER NOT NULL,
				source      TEXT NOT NULL DEFAULT 'manual',
				applied_at  DATETIME NOT NULL,
				PRIMARY KEY (entity_type, entity_id, tag_id),
				CONSTRAINT fk_et_tag FOREIGN KEY (tag_id) REFERENCES tags(id) ON DELETE CASCADE
			)`,
			`CREATE INDEX IF NOT EXISTS idx_et_tag ON entity_tags(tag_id)`,
			`CREATE INDEX IF NOT EXISTS idx_et_entity ON entity_tags(entity_type, entity_id)`,
			`CREATE TABLE IF NOT EXISTS cost_rollup (
				bucket_day  DATE NOT NULL,
				bucket_hour DATETIME NOT NULL DEFAULT '1970-01-01 00:00:00',
				entity_type TEXT NOT NULL DEFAULT '',
				entity_id   TEXT NOT NULL DEFAULT '',
				agent_name  TEXT NOT NULL DEFAULT '',
				model       TEXT NOT NULL DEFAULT '',
				tokens      INTEGER NOT NULL DEFAULT 0,
				cost_usd    REAL NOT NULL DEFAULT 0,
				PRIMARY KEY (bucket_hour, entity_type, entity_id, agent_name, model)
			)`,
			`CREATE INDEX IF NOT EXISTS idx_cr_entity ON cost_rollup(entity_type, entity_id)`,
			`CREATE INDEX IF NOT EXISTS idx_cr_agent ON cost_rollup(agent_name)`,
			`CREATE TABLE IF NOT EXISTS session_reconciliation (
				session_id      TEXT NOT NULL PRIMARY KEY,
				otel_cost_usd   REAL NOT NULL DEFAULT 0,
				ledger_cost_usd REAL NOT NULL DEFAULT 0,
				divergence_usd  REAL NOT NULL DEFAULT 0,
				computed_at     DATETIME NOT NULL
			)`,
			`CREATE INDEX IF NOT EXISTS idx_sr_divergence ON session_reconciliation(divergence_usd)`,
			`INSERT OR IGNORE INTO tags (tag_key, tag_value, is_seed, description) VALUES
				('phase','design',1,'Design or planning before implementation: shaping the approach, writing the spec/plan. Apply while the task is figuring out WHAT and HOW, before code is written.'),
				('phase','build',1,'Implementation: writing the code/content that satisfies the task. Apply once the task moves from planning into producing the change.'),
				('phase','test',1,'Verification: running tests, exercising behavior, confirming the change does what the task says. Apply during the VALIDATE phase of the execution loop.'),
				('phase','review',1,'Adversarial review of a completed change by someone other than the author. Apply during the REVIEW phase, before commit.'),
				('phase','rework',1,'Work redone after a review or validation sent it back. Apply when an entity re-enters an earlier phase to fix problems found downstream — distinguishes first-pass cost from correction cost.'),
				('work-type','feature',1,'Adds a new capability or user-visible behavior that did not exist before.'),
				('work-type','bug',1,'Fixes incorrect existing behavior. Apply when the task corrects a defect, not when it adds something new.'),
				('work-type','refactor',1,'Restructures existing code without changing its external behavior (cleanup, extraction, renaming).'),
				('work-type','infra',1,'Infrastructure, build, deploy, CI, or tooling work rather than product code.'),
				('work-type','research',1,'Investigation, spike, or exploration to reduce uncertainty; output is knowledge/a decision, not shipped code.'),
				('release','v0.1',1,'Scoped into the first release. Apply to work targeted at the v0.1 milestone.'),
				('release','unreleased',1,'Backlog not yet assigned to a release. The default until work is scheduled into a release.'),
				('priority','p0',1,'Critical / drop-everything: blocks others or breaks production. Apply sparingly.'),
				('priority','p1',1,'High priority: should be done this cycle, ahead of normal work.'),
				('priority','p2',1,'Normal priority: the default for routine work.'),
				('priority','p3',1,'Low priority / nice-to-have: do when nothing higher is pending.'),
				('progress','not-started',1,'Analytic mirror of progress (NOT the WMS state machine): no work has begun.'),
				('progress','in-progress',1,'Analytic mirror of progress (NOT the WMS state machine): actively being worked.'),
				('progress','in-review',1,'Analytic mirror of progress (NOT the WMS state machine): work done, awaiting review.'),
				('progress','done',1,'Analytic mirror of progress (NOT the WMS state machine): work complete. Faceting analytic only — the WMS status is authoritative for workflow.')`,
		},
	},
	{
		// wms-v2-entities: outcomes/outcome_edges/workunits/entity_dependencies
		// are alive and front-loaded with their full (unchanging) head shapes.
		Version: 13,
		Name:    "wms-v2-entities",
		SQL: []string{
			`CREATE TABLE IF NOT EXISTS outcomes (
				id             TEXT NOT NULL PRIMARY KEY,
				title          TEXT NOT NULL,
				description    TEXT NOT NULL,
				status         TEXT NOT NULL DEFAULT 'pending',
				prior_status   TEXT NOT NULL DEFAULT '',
				focus          TEXT NOT NULL DEFAULT '',
				origin_host    TEXT NOT NULL DEFAULT '',
				origin_session TEXT NOT NULL DEFAULT '',
				origin_agent   TEXT NOT NULL DEFAULT '',
				created_at     DATETIME NOT NULL,
				updated_at     DATETIME NOT NULL
			)`,
			`CREATE INDEX IF NOT EXISTS idx_outcomes_status ON outcomes(status)`,
			`CREATE TABLE IF NOT EXISTS outcome_edges (
				parent_id TEXT NOT NULL,
				child_id  TEXT NOT NULL,
				PRIMARY KEY (parent_id, child_id),
				CONSTRAINT fk_oe_parent FOREIGN KEY (parent_id) REFERENCES outcomes(id),
				CONSTRAINT fk_oe_child  FOREIGN KEY (child_id)  REFERENCES outcomes(id)
			)`,
			`CREATE INDEX IF NOT EXISTS idx_oe_child ON outcome_edges(child_id)`,
			`CREATE TABLE IF NOT EXISTS workunits (
				id             TEXT NOT NULL PRIMARY KEY,
				outcome_id     TEXT NOT NULL,
				title          TEXT NOT NULL,
				description    TEXT NOT NULL,
				status         TEXT NOT NULL DEFAULT 'pending',
				prior_status   TEXT NOT NULL DEFAULT '',
				agent_id       TEXT NOT NULL DEFAULT '',
				focus          TEXT NOT NULL DEFAULT '',
				origin_host    TEXT NOT NULL DEFAULT '',
				origin_session TEXT NOT NULL DEFAULT '',
				origin_agent   TEXT NOT NULL DEFAULT '',
				created_at     DATETIME NOT NULL,
				updated_at     DATETIME NOT NULL,
				CONSTRAINT fk_wu_outcome FOREIGN KEY (outcome_id) REFERENCES outcomes(id)
			)`,
			`CREATE INDEX IF NOT EXISTS idx_wu_outcome ON workunits(outcome_id)`,
			`CREATE INDEX IF NOT EXISTS idx_wu_agent ON workunits(agent_id)`,
			`CREATE INDEX IF NOT EXISTS idx_wu_status ON workunits(status)`,
			`CREATE TABLE IF NOT EXISTS entity_dependencies (
				blocker_type TEXT NOT NULL,
				blocker_id   TEXT NOT NULL,
				blocked_type TEXT NOT NULL,
				blocked_id   TEXT NOT NULL,
				created_at   DATETIME NOT NULL,
				PRIMARY KEY (blocker_type, blocker_id, blocked_type, blocked_id)
			)`,
			`CREATE INDEX IF NOT EXISTS idx_ed_blocked ON entity_dependencies(blocked_type, blocked_id)`,
			`INSERT OR IGNORE INTO tags (tag_key, tag_value, is_seed, description) VALUES
				('scope', 'strategic', 1, 'High-level initiative or program of work. Apply to outcomes that group other outcomes — the equivalent of a v1 Project.'),
				('scope', 'tactical', 1, 'Concrete measurable result within a strategic outcome. Apply to outcomes that directly parent work units — the equivalent of a v1 Goal.'),
				('resolution', 'achieved', 1, 'Outcome completed successfully. Apply when an outcome reaches done and the objective was met.'),
				('resolution', 'abandoned', 1, 'Outcome deliberately dropped. Apply when an outcome reaches done but the objective was not pursued to completion.'),
				('lifecycle', 'archived', 1, 'Entity is no longer active but retained for historical reference. Apply instead of deleting.')`,
			`DELETE FROM transition_rules WHERE entity_type IN ('project','goal','task','workitem')`,
			`INSERT INTO transition_rules (entity_type, old_status, new_status, required_role) VALUES
				('outcome', 'pending', 'active', '*'),
				('outcome', 'pending', 'blocked', '*'),
				('outcome', 'active', 'review', '*'),
				('outcome', 'active', 'blocked', '*'),
				('outcome', 'active', 'done', '*'),
				('outcome', 'review', 'active', '*'),
				('outcome', 'review', 'done', '*'),
				('outcome', 'review', 'blocked', '*'),
				('outcome', 'blocked', 'pending', '*'),
				('outcome', 'blocked', 'active', '*'),
				('outcome', 'blocked', 'review', '*'),
				('outcome', 'blocked', 'done', '*'),
				('workunit', 'pending', 'active', '*'),
				('workunit', 'pending', 'blocked', '*'),
				('workunit', 'active', 'review', '*'),
				('workunit', 'active', 'blocked', '*'),
				('workunit', 'active', 'done', '*'),
				('workunit', 'review', 'active', '*'),
				('workunit', 'review', 'done', '*'),
				('workunit', 'review', 'blocked', '*'),
				('workunit', 'blocked', 'pending', '*'),
				('workunit', 'blocked', 'active', '*'),
				('workunit', 'blocked', 'review', '*'),
				('workunit', 'blocked', 'done', '*')`,
		},
	},
	{
		// tag-categories: `category` column front-loaded on tags (v12) above.
		// The 'progress' seed (v12) is pruned here, exactly mirroring
		// mysql's own seed-then-prune. The 'project' seed mysql inserts here
		// is deliberately OMITTED — see this file's top comment on
		// mergeProjectToProduct (v27): mysql seeds 'project' at v14 then
		// merges it into 'product' at v27 on every install, fresh or not;
		// skipping the seed here reaches the same converged state (only
		// 'product' survives) without ever creating the transient key.
		Version: 14,
		Name:    "tag-categories",
		SQL: []string{
			`UPDATE tags SET category = 'lifecycle'
				WHERE tag_key IN ('phase', 'work-type', 'resolution', 'lifecycle')`,
			`DELETE FROM entity_tags WHERE tag_id IN (SELECT id FROM tags WHERE tag_key = 'progress')`,
			`DELETE FROM tags WHERE tag_key = 'progress'`,
			`INSERT OR IGNORE INTO tags (tag_key, tag_value, is_seed, category, description) VALUES
				('team', '', 1, 'context', 'Which team is working on this. Auto-set from TeamCreate.')`,
		},
	},
	{
		Version: 15,
		Name:    "worktype-lifecycle-seeds",
		SQL: []string{
			`INSERT OR IGNORE INTO tags (tag_key, tag_value, is_seed, category, description) VALUES
				('work-type', 'test', 1, 'lifecycle', 'Verification work: writing or running tests, exercising behavior to confirm correctness. Output is confidence, not new product behavior.'),
				('work-type', 'docs', 1, 'lifecycle', 'Documentation work: writing/updating docs, specs, comments. Output is prose, not code.')`,
			`UPDATE tags SET category = 'lifecycle'
				WHERE tag_key = 'work-type' AND tag_value IN ('test', 'docs')`,
		},
	},
	{
		// v1-to-v3-backfill (mysql Func backfillV1ToV3): reads FROM the v1
		// entity tables, which are empty on any fresh install (this backend
		// never creates them at all) — a genuine no-op, not just "no legacy
		// data available".
		Version: 16,
		Name:    "v1-to-v3-backfill",
	},
	{
		// v1-rename: RENAMEs the v1 tables + plane_sync, none of which exist
		// in this backend (dead on arrival — see v1/v7 above).
		Version: 17,
		Name:    "v1-rename",
	},
	{
		// tag-vocab-prune: `cardinality` column front-loaded on tags (v12).
		Version: 18,
		Name:    "tag-vocab-prune",
		SQL: []string{
			`UPDATE tags SET cardinality = 'single' WHERE tag_key IN ('project', 'priority')`,
			`UPDATE tags SET is_seed = 0 WHERE tag_key IN ('scope', 'team', 'release')`,
		},
	},
	{
		// interval-phase-column: ALTERs the dead wms_event_records table.
		Version: 19,
		Name:    "interval-phase-column",
	},
	{
		// interval-cost-columns: ALTERs the dead wms_event_records table;
		// usage_attribution.interval_id + its index are front-loaded at v12.
		Version: 20,
		Name:    "interval-cost-columns",
	},
	{
		// wms-intervals-create: the unified interval table — the SOLE
		// interval store on this backend (there is no predecessor table to
		// unify away from, since wms_event_records/agent_focus_intervals
		// were never created). Front-loaded with the full head shape,
		// including phase_assembled_at (mysql v50) so v50 below is a no-op.
		//
		// uq_open (entity_type, entity_id, kind, ended_at): SQLite, like
		// MySQL/MariaDB, treats NULL as DISTINCT within a UNIQUE index, so
		// this is a closed-interval uniqueness guard, not a single-open
		// enforcer — identical semantics to the mysql column, carried over
		// unchanged.
		Version: 21,
		Name:    "wms-intervals-create",
		SQL: []string{
			`CREATE TABLE IF NOT EXISTS wms_intervals (
				id                 INTEGER PRIMARY KEY,
				kind               TEXT NOT NULL,
				entity_type        TEXT NOT NULL,
				entity_id          TEXT NOT NULL,
				state              TEXT NOT NULL DEFAULT '',
				session_id         TEXT NOT NULL DEFAULT '',
				agent_name         TEXT NOT NULL DEFAULT '',
				host               TEXT NOT NULL DEFAULT '',
				started_at         DATETIME NOT NULL,
				ended_at           DATETIME,
				duration_ms        INTEGER,
				phase              TEXT,
				phase_source       TEXT NOT NULL DEFAULT '',
				assembled_at       DATETIME,
				phase_assembled_at DATETIME,
				cost_usd           REAL,
				cost_tokens        INTEGER,
				identity_source    TEXT NOT NULL DEFAULT ''
			)`,
			`CREATE UNIQUE INDEX IF NOT EXISTS uq_open ON wms_intervals(entity_type, entity_id, kind, ended_at)`,
			`CREATE INDEX IF NOT EXISTS idx_entity_time ON wms_intervals(entity_type, entity_id, started_at)`,
			`CREATE INDEX IF NOT EXISTS idx_started_ended ON wms_intervals(started_at, ended_at)`,
			`CREATE INDEX IF NOT EXISTS idx_ended_started ON wms_intervals(ended_at, started_at)`,
			`CREATE INDEX IF NOT EXISTS idx_duration ON wms_intervals(duration_ms)`,
			`CREATE INDEX IF NOT EXISTS idx_phase ON wms_intervals(entity_type, phase)`,
			`CREATE INDEX IF NOT EXISTS idx_assemble ON wms_intervals(ended_at, assembled_at)`,
			`CREATE INDEX IF NOT EXISTS idx_focus_lookup ON wms_intervals(session_id, agent_name, started_at)`,
			`CREATE INDEX IF NOT EXISTS idx_focus_open ON wms_intervals(session_id, agent_name, ended_at)`,
			`CREATE INDEX IF NOT EXISTS idx_kind_entity ON wms_intervals(kind, entity_type, entity_id, started_at)`,
		},
	},
	// v22 and v24 are intentionally absent: on mysql they are code-only dual-
	// write/read-cutover waves with no schema version of their own (OD-4) —
	// mirrored here by the same gap, not a step this file forgot.
	{
		// wms-intervals-backfill (mysql Func backfillWmsIntervals): copies
		// wms_event_records/agent_focus_intervals into wms_intervals.
		// Neither source table exists in this backend — no-op.
		Version: 23,
		Name:    "wms-intervals-backfill",
	},
	{
		// wms-intervals-archive: RENAMEs wms_event_records/
		// agent_focus_intervals, neither of which exist here.
		Version: 25,
		Name:    "wms-intervals-archive",
	},
	{
		Version: 26,
		Name:    "context-tag-seeds",
		SQL: []string{
			`INSERT OR IGNORE INTO tags (tag_key, tag_value, is_seed, category, cardinality, description) VALUES
				('product', '', 1, 'context', 'single', 'The ongoing product or area of work (e.g. teamster, homelab). Durable — rarely changes.'),
				('feature', '', 1, 'context', 'single', 'The specific feature being built within a product. A short slug (e.g. dashboard-rework, add-tagging). Mutually exclusive with bug.'),
				('bug', '', 1, 'context', 'single', 'The specific bug being fixed within a product. A short slug (e.g. migration-race, pie-chart-broken). Mutually exclusive with feature.')`,
		},
	},
	{
		// project-to-product (mysql Func mergeProjectToProduct): this file
		// never seeds a 'project' tag_key (see v14's comment), so there is
		// nothing for a merge to do — a genuine no-op here, unlike mysql
		// where the Func performs a real (if deterministic and idempotent)
		// merge on every install. The Stmts-only seeds mysql runs alongside
		// the Func (component/product-version stubs, the lifecycle-key
		// cardinality fix) are real data and are replayed below.
		Version: 27,
		Name:    "project-to-product",
		SQL: []string{
			`INSERT OR IGNORE INTO tags (tag_key, tag_value, is_seed, category, cardinality, description) VALUES
				('component', '', 1, 'context', 'single', 'Subsystem within a product (e.g. networking, harness, ui). Secondary grouping below product.'),
				('product-version', '', 1, 'context', 'single', 'Version or milestone being targeted (semver or milestone slug). Create-on-apply.')`,
			`UPDATE tags SET cardinality = 'single'
				WHERE tag_key IN ('phase', 'resolution', 'lifecycle')
				  AND cardinality != 'single'`,
		},
	},
	{
		// tag-value-retired: `retired` column front-loaded on tags (v12).
		Version: 28,
		Name:    "tag-value-retired",
	},
	{
		// cost-views: mysql defines two VIEWs here (cost_facts,
		// entity_tags_resolved) consumed only by the mysql package's own
		// AllocationStore/ReportingStore SQL and by internal/rollup's test
		// suite (which opens stores exclusively via storetest.Open, a
		// MySQL-only harness — see internal/store/storetest/storetest.go).
		// Neither view is part of store.Store's Go-level contract, so
		// nothing in a SQLite backend NEEDS them to exist. Deliberately not
		// created here; see this package's migrations_test.go doc comment
		// for the full rationale and what a future SQLite ReportingStore/
		// AllocationStore implementer should know if they want equivalent
		// views of their own (a new v51+ migration, translating
		// CAST(...AS UNSIGNED) -> CAST(...AS INTEGER); everything else in
		// both view bodies — COALESCE, LEFT JOIN, window functions — is
		// already portable SQL).
		Version: 29,
		Name:    "cost-views",
	},
	{
		// tag-required: `required` column front-loaded on tags (v12).
		Version: 30,
		Name:    "tag-required",
		SQL: []string{
			`UPDATE tags SET required = 1 WHERE tag_key = 'work-type'`,
		},
	},
	{
		// tag-description-widen: tags.description is already TEXT (no
		// length limit) from its v12 front-load.
		Version: 31,
		Name:    "tag-description-widen",
	},
	{
		Version: 32,
		Name:    "worktype-rubric-refine",
		SQL: []string{
			`UPDATE tags SET description = 'Investigation, audit, or synthesis whose output is knowledge (a finding or recommendation), not code or docs. Title starts Investigate/Recon/Audit/Explore/Evaluate/Inspect/Synthesize/Diagnose. Synthesis is research even under a docs/build outcome.' WHERE tag_key = 'work-type' AND tag_value = 'research'`,
			`UPDATE tags SET description = 'Authoring or rewriting documentation as the deliverable: README, architecture doc, spec, guide, comments. Output is the prose itself; title names a doc file or says write/rewrite/document. NOT investigation that feeds a doc (that is research).' WHERE tag_key = 'work-type' AND tag_value = 'docs'`,
			`UPDATE tags SET description = 'Infrastructure, build, deploy, CI, provisioning, host setup, or schema/migration plumbing: tooling/substrate, not user-facing behavior. Title: host setup, install/CI/systemd, DB schema scaffolding, exporter wiring. NOT a product capability users invoke.' WHERE tag_key = 'work-type' AND tag_value = 'infra'`,
			`UPDATE tags SET description = 'Adds a new capability that did not exist before: a new endpoint, panel, column, command, or integration. Title starts Add/Implement/Build/Create/Support and the result is new. NOT fixing broken behavior (bug), NOT restructuring code (refactor).' WHERE tag_key = 'work-type' AND tag_value = 'feature'`,
			`UPDATE tags SET description = 'Fixes incorrect existing behavior, a defect in something that already exists. Title starts Fix/Repair/Correct/Resolve, or restores a broken panel/metric/label. NOT adding something new (feature), NOT tooling/infra changes (infra).' WHERE tag_key = 'work-type' AND tag_value = 'bug'`,
			`UPDATE tags SET description = 'Validation run: exercising a deployed system end-to-end to confirm it behaves correctly. Apply when the primary output is a pass/fail verdict on deployed behavior, not new code.' WHERE tag_key = 'work-type' AND tag_value = 'test'`,
		},
	},
	{
		// widen-attribution-method: usage_attribution.method is already TEXT
		// (no length limit) from its v12 front-load.
		Version: 33,
		Name:    "widen-attribution-method",
	},
	{
		// host-user-capture: token_ledger.username / sessions.username are
		// both front-loaded already (v10 / v3).
		Version: 34,
		Name:    "host-user-capture",
	},
	{
		Version: 35,
		Name:    "recovery-evidence",
		SQL: []string{
			`CREATE TABLE IF NOT EXISTS recovery_evidence (
				message_id   TEXT NOT NULL PRIMARY KEY,
				entity_type  TEXT NOT NULL DEFAULT '',
				entity_id    TEXT NOT NULL DEFAULT '',
				setfocus_at  DATETIME NOT NULL,
				recovered_at DATETIME NOT NULL
			)`,
			`CREATE INDEX IF NOT EXISTS idx_re_entity ON recovery_evidence(entity_type, entity_id)`,
		},
	},
	{
		Version: 36,
		Name:    "seed-user-tag-key",
		SQL: []string{
			`INSERT OR IGNORE INTO tags (tag_key, tag_value, is_seed, category, cardinality, description) VALUES
				('user', '', 1, 'context', 'single', 'OS user that created the WMS entity; auto-applied at creation from the session/process user (TEAMSTER_USER else os user). Faceting key for multi-user fabrics.')`,
		},
	},
	{
		Version: 37,
		Name:    "warmup-recovery",
		SQL: []string{
			`INSERT OR IGNORE INTO tags (tag_key, tag_value, is_seed, category, cardinality, description) VALUES
				('phase', 'admin', 1, 'lifecycle', 'single', 'Orientation/warmup/coordination cost before the session declared a work focus.')`,
			`CREATE TABLE IF NOT EXISTS warmup_evidence (
				message_id       TEXT NOT NULL PRIMARY KEY,
				entity_type      TEXT NOT NULL DEFAULT '',
				entity_id        TEXT NOT NULL DEFAULT '',
				warmup_start     DATETIME NOT NULL,
				first_focus_at   DATETIME NOT NULL,
				recovered_at     DATETIME NOT NULL
			)`,
			`CREATE INDEX IF NOT EXISTS idx_we_entity ON warmup_evidence(entity_type, entity_id)`,
		},
	},
	{
		// synthesis-evidence: front-loaded with confidence already TEXT (no
		// length limit), so v48's later widen is a no-op.
		Version: 38,
		Name:    "synthesis-evidence",
		SQL: []string{
			`CREATE TABLE IF NOT EXISTS synthesis_evidence (
				message_id       TEXT NOT NULL PRIMARY KEY,
				entity_type      TEXT NOT NULL DEFAULT '',
				entity_id        TEXT NOT NULL DEFAULT '',
				session_id       TEXT NOT NULL DEFAULT '',
				confidence       TEXT NOT NULL DEFAULT '',
				evidence_excerpt TEXT NOT NULL,
				mapping_source   TEXT NOT NULL DEFAULT '',
				recovered_at     DATETIME NOT NULL
			)`,
			`CREATE INDEX IF NOT EXISTS idx_se_entity ON synthesis_evidence(entity_type, entity_id)`,
			`CREATE INDEX IF NOT EXISTS idx_se_session ON synthesis_evidence(session_id)`,
			`INSERT OR IGNORE INTO tags (tag_key, tag_value, is_seed, category, cardinality, description) VALUES
				('source', '', 1, 'context', 'single', 'Provenance marker for WMS entities created by automated processes (e.g. source:synthesized for LLM-synthesized outcomes).')`,
		},
	},
	{
		Version: 39,
		Name:    "gap-recovery",
		SQL: []string{
			`CREATE TABLE IF NOT EXISTS gap_evidence (
				message_id           TEXT NOT NULL PRIMARY KEY,
				entity_type          TEXT NOT NULL DEFAULT '',
				entity_id            TEXT NOT NULL DEFAULT '',
				session_id           TEXT NOT NULL DEFAULT '',
				agent_name           TEXT NOT NULL DEFAULT '',
				resolution_method    TEXT NOT NULL DEFAULT '',
				resolved_from_entity TEXT NOT NULL DEFAULT '',
				recovered_at         DATETIME NOT NULL
			)`,
			`CREATE INDEX IF NOT EXISTS idx_ge_entity ON gap_evidence(entity_type, entity_id)`,
			`CREATE INDEX IF NOT EXISTS idx_ge_session ON gap_evidence(session_id)`,
		},
	},
	{
		Version: 40,
		Name:    "required-phase-product",
		SQL: []string{
			`UPDATE tags SET required = 1 WHERE tag_key = 'phase'`,
			`UPDATE tags SET required = 1 WHERE tag_key = 'product'`,
		},
	},
	{
		// entity-tags-resolved-promote-lifecycle: extends the entity_tags_resolved
		// VIEW this file does not create (see v29's comment) — no-op.
		Version: 41,
		Name:    "entity-tags-resolved-promote-lifecycle",
	},
	{
		// outcome-cost-rollup: front-loaded with the bucket_hour PK v43 adds
		// on mysql, so v43 below is a no-op for this table too.
		Version: 42,
		Name:    "outcome-cost-rollup",
		SQL: []string{
			`CREATE TABLE IF NOT EXISTS outcome_cost_rollup (
				bucket_day  DATE NOT NULL,
				bucket_hour DATETIME NOT NULL DEFAULT '1970-01-01 00:00:00',
				outcome_id  TEXT NOT NULL,
				source_type TEXT NOT NULL,
				source_id   TEXT NOT NULL DEFAULT '',
				model       TEXT NOT NULL DEFAULT '',
				agent_name  TEXT NOT NULL DEFAULT '',
				tokens      INTEGER NOT NULL DEFAULT 0,
				cost_usd    REAL NOT NULL DEFAULT 0,
				PRIMARY KEY (bucket_hour, outcome_id, source_type, source_id, model, agent_name)
			)`,
			`CREATE INDEX IF NOT EXISTS idx_ocr_outcome ON outcome_cost_rollup(outcome_id)`,
			`CREATE INDEX IF NOT EXISTS idx_ocr_day ON outcome_cost_rollup(bucket_day)`,
		},
	},
	{
		// cost-rollup-hourly-grain: both cost_rollup (v12) and
		// outcome_cost_rollup (v42) are already front-loaded with the
		// bucket_hour-inclusive primary key this step adds on mysql.
		Version: 43,
		Name:    "cost-rollup-hourly-grain",
	},
	{
		// tag-conventions: scope/exclusion_group/auto_extract/interview are
		// all front-loaded on tags (v12).
		Version: 44,
		Name:    "tag-conventions",
		SQL: []string{
			`UPDATE tags SET scope = 'outcome' WHERE tag_key IN ('product','priority','product-version','feature','bug')`,
			`UPDATE tags SET scope = 'workunit' WHERE tag_key IN ('component','phase','work-type','resolution')`,
			`UPDATE tags SET exclusion_group = 'work-scope' WHERE tag_key IN ('feature','bug')`,
			`UPDATE tags SET auto_extract = 'git' WHERE tag_key LIKE 'github.%' OR tag_key LIKE 'gitlab.%' OR tag_key LIKE 'git.%' OR tag_key LIKE 'jira.%' OR tag_key LIKE 'linear.%'`,
			`UPDATE tags SET interview = 'auto' WHERE tag_key LIKE 'github.%' OR tag_key LIKE 'gitlab.%' OR tag_key LIKE 'git.%'`,
			`UPDATE tags SET interview = 'skip' WHERE tag_key IN ('phase','work-type','resolution','lifecycle','component','user','source')`,
		},
	},
	{
		Version: 45,
		Name:    "brief-directive-recovery",
		SQL: []string{
			`CREATE TABLE IF NOT EXISTS directive_evidence (
				message_id     TEXT NOT NULL PRIMARY KEY,
				entity_type    TEXT NOT NULL DEFAULT '',
				entity_id      TEXT NOT NULL DEFAULT '',
				session_id     TEXT NOT NULL DEFAULT '',
				agent_name     TEXT NOT NULL DEFAULT '',
				directive_type TEXT NOT NULL DEFAULT '',
				directive_id   TEXT NOT NULL DEFAULT '',
				recovered_at   DATETIME NOT NULL
			)`,
			`CREATE INDEX IF NOT EXISTS idx_de_entity ON directive_evidence(entity_type, entity_id)`,
			`CREATE INDEX IF NOT EXISTS idx_de_session ON directive_evidence(session_id)`,
		},
	},
	{
		Version: 46,
		Name:    "focus-interval-repair",
		SQL: []string{
			`CREATE TABLE IF NOT EXISTS focus_interval_repair (
				interval_id     INTEGER NOT NULL PRIMARY KEY,
				prior_ended_at  DATETIME,
				new_ended_at    DATETIME,
				repaired_at     DATETIME NOT NULL
			)`,
		},
	},
	{
		// lifecycle-category-backfill: a drift repair for rows a runtime bug
		// could have miscategorized on a live mysql hub. Harmless to replay
		// verbatim here — it matches nothing (v14/v15 already set these
		// categories correctly) but costs nothing to keep for parity.
		Version: 47,
		Name:    "lifecycle-category-backfill",
		SQL: []string{
			`UPDATE tags SET category = 'lifecycle'
				WHERE tag_key IN ('phase', 'work-type', 'resolution', 'lifecycle')
				  AND category != 'lifecycle'`,
		},
	},
	{
		// widen-synthesis-confidence: synthesis_evidence.confidence is
		// already TEXT (no length limit) from its v38 front-load.
		Version: 48,
		Name:    "widen-synthesis-confidence",
	},
	{
		// add-facet-source: `facet_source` column front-loaded on tags (v12).
		Version: 49,
		Name:    "add-facet-source",
		SQL: []string{
			`UPDATE tags SET facet_source = 'work-type' WHERE tag_key IN ('feature', 'bug') AND facet_source = ''`,
			`INSERT OR IGNORE INTO tags (tag_key, tag_value, is_seed, category, cardinality, description, scope, exclusion_group, interview, facet_source)
			 VALUES
			 ('refactor', '', 1, 'context', 'single', 'Refactor slug — identifies the specific refactoring purpose', 'outcome', 'work-scope', 'propose', 'work-type'),
			 ('infra', '', 1, 'context', 'single', 'Infrastructure slug — identifies the specific infra work', 'outcome', 'work-scope', 'propose', 'work-type'),
			 ('docs', '', 1, 'context', 'single', 'Documentation slug — identifies the specific doc effort', 'outcome', 'work-scope', 'propose', 'work-type'),
			 ('research', '', 1, 'context', 'single', 'Research slug — identifies the specific investigation', 'outcome', 'work-scope', 'propose', 'work-type'),
			 ('test', '', 1, 'context', 'single', 'Test slug — identifies the specific validation target', 'outcome', 'work-scope', 'propose', 'work-type'),
			 ('admin', '', 1, 'context', 'single', 'Admin slug — identifies the specific admin task', 'outcome', 'work-scope', 'propose', 'work-type')`,
			`UPDATE tags SET facet_source = 'work-type', scope = 'outcome', exclusion_group = 'work-scope', interview = 'propose', cardinality = 'single'
			 WHERE tag_key IN ('refactor', 'infra', 'docs', 'research', 'test', 'admin') AND facet_source = ''`,
			`UPDATE tags SET exclusion_group = 'work-scope' WHERE tag_key IN ('feature', 'bug') AND exclusion_group = ''`,
		},
	},
	{
		// phase-assembled-at-decouple: `phase_assembled_at` column
		// front-loaded on wms_intervals (v21). The backfill UPDATE is
		// replayed verbatim for fidelity, though wms_intervals is always
		// empty at migration time (no rows can have a non-null phase yet),
		// so it is a genuine no-op in practice.
		Version: 50,
		Name:    "phase-assembled-at-decouple",
		SQL: []string{
			`UPDATE wms_intervals SET phase_assembled_at = assembled_at WHERE phase IS NOT NULL AND phase != ''`,
		},
	},
	{
		// codex-support: sessions/token_ledger column additions front-loaded
		// into v3/v10 above (see their comments). No SQL to replay here --
		// this entry exists only to keep version numbers aligned with mysql.
		Version: 51,
		Name:    "codex-support",
	},
	{
		// muster-sessions-columns: front-loaded into v3 above.
		Version: 52,
		Name:    "muster-sessions-columns",
	},
	{
		// muster-agent-roster: new table. Front-loaded here at its first
		// version with its complete head shape (matching mysql v53).
		Version: 53,
		Name:    "muster-agent-roster",
		SQL: []string{
			`CREATE TABLE IF NOT EXISTS agent_roster (
				roster_id    TEXT NOT NULL,
				session_id   TEXT DEFAULT NULL,
				agent_name   TEXT NOT NULL DEFAULT '',
				host         TEXT NOT NULL DEFAULT '',
				runtime      TEXT NOT NULL DEFAULT '',
				model        TEXT NOT NULL DEFAULT '',
				relationship TEXT NOT NULL DEFAULT '',
				team_name    TEXT NOT NULL DEFAULT '',
				bus_team     TEXT NOT NULL DEFAULT '',
				parent_ref   TEXT DEFAULT NULL,
				created_at   DATETIME NOT NULL,
				bound_at     DATETIME DEFAULT NULL,
				PRIMARY KEY (roster_id)
			)`,
			`CREATE UNIQUE INDEX IF NOT EXISTS uq_roster_identity ON agent_roster(session_id, agent_name)`,
			`CREATE INDEX IF NOT EXISTS idx_roster_host ON agent_roster(host)`,
			`CREATE INDEX IF NOT EXISTS idx_roster_bus_team ON agent_roster(bus_team)`,
			`CREATE INDEX IF NOT EXISTS idx_roster_parent ON agent_roster(parent_ref)`,
		},
	},
	{
		// muster-agent-tokens: new table. Front-loaded here at its first
		// version with its complete head shape (matching mysql v54).
		Version: 54,
		Name:    "muster-agent-tokens",
		SQL: []string{
			`CREATE TABLE IF NOT EXISTS agent_tokens (
				token_hash   TEXT NOT NULL,
				roster_id    TEXT NOT NULL,
				issued_at    DATETIME NOT NULL,
				expires_at   DATETIME DEFAULT NULL,
				revoked_at   DATETIME DEFAULT NULL,
				last_used_at DATETIME DEFAULT NULL,
				PRIMARY KEY (token_hash)
			)`,
			`CREATE INDEX IF NOT EXISTS idx_tokens_roster ON agent_tokens(roster_id)`,
		},
	},
	{
		// agent-health-gauge: new table. Front-loaded here at its first
		// version with its complete head shape (matching mysql v55).
		// JSON columns become TEXT (SQLite has no JSON type; the driver
		// stores/retrieves them as text). TINYINT(1) → INTEGER.
		// ON UPDATE CURRENT_TIMESTAMP(6) has no SQLite equivalent;
		// the application layer sets updated_at on every write.
		Version: 55,
		Name:    "agent-health-gauge",
		SQL: []string{
			`CREATE TABLE IF NOT EXISTS agent_health_gauge (
				host                    TEXT NOT NULL,
				session_id              TEXT NOT NULL,
				agent_name              TEXT NOT NULL DEFAULT '',
				roster_id               TEXT DEFAULT NULL,
				runtime                 TEXT NOT NULL DEFAULT 'claude_code',
				model                   TEXT NOT NULL DEFAULT '',
				long_context_active     INTEGER NOT NULL DEFAULT 0,
				context_window_tokens   INTEGER NOT NULL DEFAULT 0,
				context_tokens_used     INTEGER NOT NULL DEFAULT 0,
				context_tokens_free     INTEGER NOT NULL DEFAULT 0,
				context_fill_pct        REAL NOT NULL DEFAULT 0,
				context_reset_suspected INTEGER NOT NULL DEFAULT 0,
				composition_json        TEXT DEFAULT NULL,
				tokens_in_total         INTEGER NOT NULL DEFAULT 0,
				tokens_out_total        INTEGER NOT NULL DEFAULT 0,
				tool_call_counts_json   TEXT DEFAULT NULL,
				last_activity_ts        DATETIME DEFAULT NULL,
				last_activity_tool      TEXT NOT NULL DEFAULT '',
				last_activity_display   TEXT NOT NULL DEFAULT '',
				pressure_level          TEXT NOT NULL DEFAULT 'ok',
				pressure_level_since    DATETIME DEFAULT NULL,
				collector_status        TEXT NOT NULL DEFAULT 'fresh',
				updated_at              DATETIME NOT NULL,
				fidelity_notes          TEXT DEFAULT NULL,
				PRIMARY KEY (host, session_id, agent_name)
			)`,
			`CREATE INDEX IF NOT EXISTS idx_gauge_roster ON agent_health_gauge(roster_id)`,
			`CREATE INDEX IF NOT EXISTS idx_gauge_updated ON agent_health_gauge(updated_at)`,
		},
	},
	{
		// Mirrors mysql v56: context_source distinguishes an authoritative
		// statusLine-reported context window from health-collector's own
		// model-name heuristic.
		Version: 56,
		Name:    "gauge-context-source",
		SQL: []string{
			`ALTER TABLE agent_health_gauge
				ADD COLUMN context_source TEXT NOT NULL DEFAULT 'heuristic'`,
		},
	},
	{
		// Mirrors mysql v57: session_cost_usd carries statusLine's
		// cost.total_cost_usd (POST /context).
		Version: 57,
		Name:    "gauge-session-cost",
		SQL: []string{
			`ALTER TABLE agent_health_gauge
				ADD COLUMN session_cost_usd REAL NOT NULL DEFAULT 0`,
		},
	},
	{
		// Mirrors mysql v58: tool_calls_total is a materialized scalar sum
		// of the tool counts already carried (unstructured) in
		// tool_call_counts_json.
		Version: 58,
		Name:    "gauge-tool-calls-total",
		SQL: []string{
			`ALTER TABLE agent_health_gauge
				ADD COLUMN tool_calls_total INTEGER NOT NULL DEFAULT 0`,
		},
	},
	{
		// Mirrors mysql v59: statusline_json holds statusLine fields that
		// don't warrant their own column.
		Version: 59,
		Name:    "gauge-statusline-json",
		SQL: []string{
			`ALTER TABLE agent_health_gauge
				ADD COLUMN statusline_json TEXT DEFAULT NULL`,
		},
	},
	{
		Version: 60,
		Name:    "gauge-context-reported-at",
		SQL: []string{
			`ALTER TABLE agent_health_gauge
				ADD COLUMN context_reported_at DATETIME DEFAULT NULL`,
		},
	},
	{
		Version: 61,
		Name:    "job-heartbeats",
		SQL: []string{
			`CREATE TABLE IF NOT EXISTS job_heartbeats (
				job_name    TEXT NOT NULL PRIMARY KEY,
				last_run_at DATETIME NOT NULL
			)`,
		},
	},
	{
		// agent-id is CC's stable per-instance identifier — see the identical
		// comment on the mysql backend's v63 "roster-agent-id" migration.
		Version: 62,
		Name:    "roster-agent-id",
		SQL: []string{
			`ALTER TABLE agent_roster ADD COLUMN agent_id TEXT NOT NULL DEFAULT ''`,
			`CREATE INDEX IF NOT EXISTS idx_roster_agent_id ON agent_roster(session_id, agent_id)`,
		},
	},
	{
		// Mirrors mysql v64 "worktype-cardinality-fix": work-type was omitted
		// from the phase/resolution/lifecycle single-cardinality fix and stayed
		// at the multi default, disabling TagEntity's replace-not-accumulate
		// guard for work-type. Key-only fix; existing entity_tags are untouched.
		Version: 63,
		Name:    "worktype-cardinality-fix",
		SQL: []string{
			`UPDATE tags SET cardinality = 'single'
				WHERE tag_key = 'work-type' AND cardinality != 'single'`,
		},
	},
	{
		// Mirrors mysql v65 "outcome-true-cost-rollup" (WP3 stage 1): see that
		// migration's comment for the full rationale. relation_kind/miss_class/
		// depth are populated by WP3 stage 2; stage 1 writes '' into both.
		Version: 64,
		Name:    "outcome-true-cost-rollup",
		SQL: []string{
			`CREATE TABLE IF NOT EXISTS outcome_true_cost_rollup (
				bucket_day    DATE NOT NULL,
				bucket_hour   DATETIME NOT NULL,
				outcome_id    TEXT NOT NULL,
				source_type   TEXT NOT NULL,
				source_id     TEXT NOT NULL DEFAULT '',
				relation_kind TEXT NOT NULL DEFAULT '',
				miss_class    TEXT NOT NULL DEFAULT '',
				depth         INTEGER NOT NULL DEFAULT 0,
				model         TEXT NOT NULL DEFAULT '',
				agent_name    TEXT NOT NULL DEFAULT '',
				tokens        INTEGER NOT NULL DEFAULT 0,
				cost_usd      REAL NOT NULL DEFAULT 0,
				PRIMARY KEY (bucket_hour, outcome_id, source_type, source_id, relation_kind, model, agent_name)
			)`,
			`CREATE INDEX IF NOT EXISTS idx_tcr_outcome ON outcome_true_cost_rollup(outcome_id)`,
			`CREATE INDEX IF NOT EXISTS idx_tcr_day ON outcome_true_cost_rollup(bucket_day)`,
			`CREATE INDEX IF NOT EXISTS idx_tcr_kind ON outcome_true_cost_rollup(relation_kind)`,
		},
	},
	{
		// Mirrors mysql v66 "wp2-phase-worktype-weed": see that migration's
		// comment for the full rationale (WP2-phase-reconciliation.md,
		// TAXONOMY.md). Dialect differences only:
		//   - INSERT IGNORE -> INSERT OR IGNORE
		//   - UTC_TIMESTAMP(6) -> CURRENT_TIMESTAMP (audit rows; SQLite has no
		//     microsecond-precision timestamp function, matching this backend's
		//     existing DATETIME-without-fractional-seconds convention)
		//   - the "delete conflicting row before remap" collision guard cannot
		//     use MySQL's multi-table JOIN-DELETE form (SQLite has no such
		//     syntax) -- rewritten as a correlated-subquery DELETE ... WHERE
		//     EXISTS, which SQLite supports natively (no MySQL-style "can't
		//     specify target table for update in FROM clause" restriction here).
		//   - the plain tag_id remap UPDATEs are unchanged: MySQL and SQLite both
		//     accept a scalar subquery in SET/WHERE against a DIFFERENT table
		//     (tags, not entity_tags), so no dialect split was needed there.
		Version: 65,
		Name:    "wp2-phase-worktype-weed",
		SQL: []string{
			`CREATE TABLE IF NOT EXISTS wp2_migration_audit (
				id           INTEGER PRIMARY KEY AUTOINCREMENT,
				entity_type  TEXT NOT NULL,
				entity_id    TEXT NOT NULL,
				tag_key      TEXT NOT NULL,
				old_value    TEXT NOT NULL,
				new_value    TEXT NOT NULL,
				migrated_at  DATETIME NOT NULL
			)`,
			`CREATE INDEX IF NOT EXISTS idx_wp2audit_entity ON wp2_migration_audit(entity_type, entity_id)`,

			// --- PART 1: phase reconciliation + rename -------------------------

			// required=1: v40-equivalent requires EVERY row of the phase key,
			// not just the key overall — ListTags/wms.Tag.Required reads the
			// per-row column directly, no key-level derivation in Go.
			`INSERT OR IGNORE INTO tags (tag_key, tag_value, is_seed, category, cardinality, required, description) VALUES
				('phase','iterate',1,'lifecycle','single',1,'Correction made BEFORE delivery — the build→test→iterate loop within a WorkUnit, re-entering an earlier phase to fix problems found before the work is accepted. NOT taxed: it is the cost of doing the work, not a penalty. Distinct from post-delivery rework, which is recorded as a typed relation edge to prior DELIVERED work, never as a phase value. Apply when an entity re-enters design/build/test after review sends it back, before acceptance.')`,

			`UPDATE wms_intervals SET phase = 'iterate'
				WHERE phase = 'rework' AND phase_source != 'warmup_recovery'`,

			`INSERT INTO wp2_migration_audit (entity_type, entity_id, tag_key, old_value, new_value, migrated_at)
				SELECT et.entity_type, et.entity_id, 'phase', 'rework', 'iterate', CURRENT_TIMESTAMP
				FROM entity_tags et JOIN tags t ON t.id = et.tag_id
				WHERE t.tag_key = 'phase' AND t.tag_value = 'rework'`,
			`UPDATE entity_tags
				SET tag_id = (SELECT id FROM tags WHERE tag_key = 'phase' AND tag_value = 'iterate')
				WHERE tag_id = (SELECT id FROM tags WHERE tag_key = 'phase' AND tag_value = 'rework')`,

			`UPDATE tags SET retired = 1
				WHERE tag_key = 'phase'
				  AND tag_value NOT IN ('design','build','test','review','rework','iterate','admin')
				  AND retired = 0`,

			`UPDATE tags SET retired = 1 WHERE tag_key = 'phase' AND tag_value = 'rework'`,

			// --- PART 2: work-type vocabulary weed (TAXONOMY.md § 18→11) -------

			`INSERT OR IGNORE INTO tags (tag_key, tag_value, is_seed, category, cardinality, description) VALUES
				('work-type','polish',0,'lifecycle','single',''),
				('work-type','investigation',0,'lifecycle','single',''),
				('work-type','admin',0,'lifecycle','single',''),
				('work-type','processor',0,'lifecycle','single','')`,
			// required=1: v30-equivalent requires EVERY row of the work-type
			// key, not just the key overall (same reasoning as phase:iterate
			// above) — heals both the freshly-inserted rows and any
			// pre-existing create-on-apply row.
			`UPDATE tags SET is_seed = 1, category = 'lifecycle', cardinality = 'single', required = 1
				WHERE tag_key = 'work-type' AND tag_value IN ('polish','investigation','admin','processor')`,

			`INSERT INTO wp2_migration_audit (entity_type, entity_id, tag_key, old_value, new_value, migrated_at)
				SELECT et.entity_type, et.entity_id, 'work-type', 'rework', 'bug', CURRENT_TIMESTAMP
				FROM entity_tags et JOIN tags t ON t.id = et.tag_id
				WHERE t.tag_key = 'work-type' AND t.tag_value = 'rework'`,
			`DELETE FROM entity_tags
				WHERE tag_id = (SELECT id FROM tags WHERE tag_key = 'work-type' AND tag_value = 'rework')
				  AND EXISTS (
					SELECT 1 FROM entity_tags et2
					WHERE et2.entity_type = entity_tags.entity_type
					  AND et2.entity_id = entity_tags.entity_id
					  AND et2.tag_id = (SELECT id FROM tags WHERE tag_key = 'work-type' AND tag_value = 'bug')
				  )`,
			`UPDATE entity_tags
				SET tag_id = (SELECT id FROM tags WHERE tag_key = 'work-type' AND tag_value = 'bug')
				WHERE tag_id = (SELECT id FROM tags WHERE tag_key = 'work-type' AND tag_value = 'rework')`,

			`INSERT INTO wp2_migration_audit (entity_type, entity_id, tag_key, old_value, new_value, migrated_at)
				SELECT et.entity_type, et.entity_id, 'work-type', 'review', 'admin', CURRENT_TIMESTAMP
				FROM entity_tags et JOIN tags t ON t.id = et.tag_id
				WHERE t.tag_key = 'work-type' AND t.tag_value = 'review'`,
			`DELETE FROM entity_tags
				WHERE tag_id = (SELECT id FROM tags WHERE tag_key = 'work-type' AND tag_value = 'review')
				  AND EXISTS (
					SELECT 1 FROM entity_tags et2
					WHERE et2.entity_type = entity_tags.entity_type
					  AND et2.entity_id = entity_tags.entity_id
					  AND et2.tag_id = (SELECT id FROM tags WHERE tag_key = 'work-type' AND tag_value = 'admin')
				  )`,
			`UPDATE entity_tags
				SET tag_id = (SELECT id FROM tags WHERE tag_key = 'work-type' AND tag_value = 'admin')
				WHERE tag_id = (SELECT id FROM tags WHERE tag_key = 'work-type' AND tag_value = 'review')`,

			`INSERT INTO wp2_migration_audit (entity_type, entity_id, tag_key, old_value, new_value, migrated_at)
				SELECT et.entity_type, et.entity_id, 'work-type', 'security', 'investigation', CURRENT_TIMESTAMP
				FROM entity_tags et JOIN tags t ON t.id = et.tag_id
				WHERE t.tag_key = 'work-type' AND t.tag_value = 'security'`,
			`DELETE FROM entity_tags
				WHERE tag_id = (SELECT id FROM tags WHERE tag_key = 'work-type' AND tag_value = 'security')
				  AND EXISTS (
					SELECT 1 FROM entity_tags et2
					WHERE et2.entity_type = entity_tags.entity_type
					  AND et2.entity_id = entity_tags.entity_id
					  AND et2.tag_id = (SELECT id FROM tags WHERE tag_key = 'work-type' AND tag_value = 'investigation')
				  )`,
			`UPDATE entity_tags
				SET tag_id = (SELECT id FROM tags WHERE tag_key = 'work-type' AND tag_value = 'investigation')
				WHERE tag_id = (SELECT id FROM tags WHERE tag_key = 'work-type' AND tag_value = 'security')`,

			`UPDATE tags SET retired = 1
				WHERE tag_key = 'work-type' AND tag_value IN ('bugfix','build','design','review','rework','ops','security')`,

			`UPDATE tags SET description = 'Delivers a capability the system did not have before — a new endpoint, panel, column, command, or integration. Titles typically start Add/Implement/Build/Create/Support. NOT restoring broken behavior (bug). NOT improving how an existing capability looks or feels (polish). NOT tooling nobody invokes as a product capability (infra).'
				WHERE tag_key = 'work-type' AND tag_value = 'feature'`,
			`UPDATE tags SET description = 'Restores intended behavior that the system currently gets wrong — a defined correct behavior with an observable deviation from it. Titles typically start Fix/Repair/Correct/Resolve. NOT works-as-intended-but-rough (polish: would a user file it as broken? bug. As could-be-nicer? polish). NOT diagnosing why it is wrong (investigation). NOT fixing tooling rather than product behavior (infra).'
				WHERE tag_key = 'work-type' AND tag_value = 'bug'`,
			`UPDATE tags SET description = 'Restructures existing code without changing its external behavior — extraction, renaming, decomposition, API-boundary cleanup. Done means the same observable behavior with better internals. NOT any behavior change, however small (feature/bug/polish). NOT repo or process housekeeping (admin).'
				WHERE tag_key = 'work-type' AND tag_value = 'refactor'`,
			`UPDATE tags SET description = 'Improves the look or experience of a delivered capability, without adding capability or fixing a defect — expected follow-up, because polish details aren’t discoverable until the function exists.'
				WHERE tag_key = 'work-type' AND tag_value = 'polish'`,
			`UPDATE tags SET description = 'Produces documentation as the deliverable — the prose itself: README, architecture doc, spec, guide, comments. Title names a doc file or says write/rewrite/document. NOT investigation or research that feeds a doc — synthesis is research even under a docs outcome.'
				WHERE tag_key = 'work-type' AND tag_value = 'docs'`,
			`UPDATE tags SET description = 'Executes a predefined check to produce a pass/fail verdict on something already built — acceptance runs, smoke tests, cleanroom installs, live validation of a shipped fix. NOT testing while building (phase:test inside the deliverable’s own WorkUnit). NOT working out why something fails (investigation). Tiebreaker: if the next step depends on what you find, you are investigating; if you could hand the procedure to a checklist, it is test.'
				WHERE tag_key = 'work-type' AND tag_value = 'test'`,
			`UPDATE tags SET description = 'Answers one specific closed-ended question: does X work? what caused Y? A symptom, claim, or doubt is in hand; the output is a yes/no/root-cause answer. Titles typically start Verify/Determine/Diagnose/Triage. NOT open-ended exploration of an option space (research). NOT running a predefined check whose question is already settled (test).'
				WHERE tag_key = 'work-type' AND tag_value = 'investigation'`,
			`UPDATE tags SET description = 'Explores an open problem space to produce knowledge, a design, or a recommendation — option surveys, synthesis of scattered knowledge into a design for a human. Titles typically start Explore/Design/Evaluate/Synthesize/Recon. NOT settling one specific existing question (investigation). NOT authoring the document that presents finished knowledge (docs).'
				WHERE tag_key = 'work-type' AND tag_value = 'research'`,
			`UPDATE tags SET description = 'Builds, changes, or operates the tooling, hosts, CI, deploy, and data substrate the product runs on — provisioning, install/systemd work, schema scaffolding, exporter wiring, test harnesses, dev tooling, and operating live systems (deploys, upgrades, service surgery). NOT a product capability users invoke (feature). NOT a fix to product behavior (bug). NOT project records and process (admin).'
				WHERE tag_key = 'work-type' AND tag_value = 'infra'`,
			`UPDATE tags SET description = 'Maintains the project’s process and records rather than its code or machinery — release prep, branch consolidation, repo hygiene, WMS and tag stewardship, data cleanup, bootstrap ceremony. NOT anything users or machines consume (feature/infra). NOT code restructuring (refactor).'
				WHERE tag_key = 'work-type' AND tag_value = 'admin'`,
			`UPDATE tags SET description = 'Unattended, per-item pipeline work whose deliverable is processed or classified data — schedule-, queue-, or per-item-driven runs: the slug processor, the sweep’s synthesis pass, ingest jobs. NOT human-directed work of any kind. NOT infra (the substrate the job runs ON, not the job itself). NOT research (research yields a finding for a human).'
				WHERE tag_key = 'work-type' AND tag_value = 'processor'`,

			// --- PART 3: slug key changes ---------------------------------------

			`INSERT OR IGNORE INTO tags (tag_key, tag_value, is_seed, category, cardinality, description, scope, exclusion_group, interview, facet_source)
				VALUES ('polish', '', 1, 'context', 'single', 'Polish slug — identifies the specific polish/experience-refinement effort', 'outcome', 'work-scope', 'propose', 'work-type')`,
			`UPDATE tags SET facet_source = 'work-type', scope = 'outcome', exclusion_group = 'work-scope', interview = 'propose', cardinality = 'single'
				WHERE tag_key = 'polish' AND facet_source = ''`,

			`UPDATE tags SET retired = 1 WHERE tag_key = 'rework'`,

			// Belt-and-suspenders: mirrors the mysql backend's identical catch-all
			// — both phase and work-type are already-required keys, so every row
			// of either must carry required=1.
			`UPDATE tags SET required = 1 WHERE tag_key IN ('phase', 'work-type') AND required != 1`,

			// Belt-and-suspenders, is_seed: mirrors the mysql backend's
			// identical catch-all — v15's INSERT IGNORE seed for work-type:
			// test/docs is a no-op if the row already existed via
			// create-on-apply before v15 ran, leaving is_seed=0 forever.
			// Closes the whole class for all 11 surviving work-type values.
			`UPDATE tags SET is_seed = 1
				WHERE tag_key = 'work-type'
				  AND tag_value IN ('feature','bug','refactor','polish','docs','test','investigation','research','infra','admin','processor')
				  AND is_seed != 1`,
		},
	},
	{
		// Mirrors mysql v67 "relation-kinds": see that migration's comment for
		// the full rationale (WP3-relations-reporting.md §3.2). Dialect
		// differences only: TINYINT(1) -> INTEGER, INSERT IGNORE -> INSERT OR
		// IGNORE.
		Version: 66,
		Name:    "relation-kinds",
		SQL: []string{
			`CREATE TABLE IF NOT EXISTS relation_kinds (
				kind        TEXT NOT NULL,
				taxable     INTEGER NOT NULL DEFAULT 0,
				miss_class  TEXT NOT NULL DEFAULT '',
				lineage     INTEGER NOT NULL DEFAULT 1,
				is_seed     INTEGER NOT NULL DEFAULT 1,
				description TEXT NOT NULL DEFAULT '',
				PRIMARY KEY (kind)
			)`,
			`INSERT OR IGNORE INTO relation_kinds (kind, taxable, miss_class, lineage, description) VALUES
				('remediates',           1, 'code',   1, 'Fixes a defect in delivered work: it did not do what it was specified to do. Operator category 2 (shipped-to-bug). Counts as rework tax.'),
				('addresses-limitation', 1, 'design', 1, 'Removes an unintended functional constraint in delivered work: it did what was asked, but the result could not be used as needed. Operator category 3. Counts as rework tax.'),
				('fulfills-realization', 1, 'spec',   1, 'Supplies a requirement the delivered work should have had but nobody identified at the time. Operator category 4 (specification miss, not a code miss). Counts as rework tax.'),
				('reverts',              1, 'code',   1, 'Undoes delivered work because shipping it was itself the error. Counts as rework tax.'),
				('supersedes',           0, '',       1, 'Replaces delivered work because requirements, scale, or environment changed. The prior work was right for its time. Records lineage; NOT taxed.'),
				('follows-up-on',        0, '',       1, 'A planned continuation of delivered work that was complete and correct. Records lineage; NOT taxed.'),
				('discovered-during',    0, '',       0, 'This work was surfaced while doing the target, but is not a correction of it. Records provenance only; NOT taxed and NOT lineage.'),
				('duplicate-of',         0, '',       0, 'The same work tracked twice — an intake error. Flags a merge candidate; NOT taxed.')`,
		},
	},
	{
		// Mirrors mysql v68 "outcome-relations": see that migration's comment
		// for the full rationale (WP3-relations-reporting.md §3.3). Dialect
		// differences only: VARCHAR(n) -> TEXT (SQLite ignores length),
		// BIGINT UNSIGNED AUTO_INCREMENT -> INTEGER PRIMARY KEY AUTOINCREMENT,
		// DATETIME(6) -> DATETIME (no microsecond precision, matching this
		// backend's existing convention), inline INDEX(...) clauses -> separate
		// CREATE INDEX statements (SQLite has no inline index syntax). No FK
		// constraints, same reasoning as entity_dependencies and the mysql step.
		Version: 67,
		Name:    "outcome-relations",
		SQL: []string{
			`CREATE TABLE IF NOT EXISTS outcome_relations (
				id          INTEGER PRIMARY KEY AUTOINCREMENT,
				kind        TEXT NOT NULL,
				from_type   TEXT NOT NULL,
				from_id     TEXT NOT NULL,
				to_type     TEXT NOT NULL,
				to_id       TEXT NOT NULL,
				created_at  DATETIME NOT NULL,
				created_by  TEXT NOT NULL DEFAULT '',
				source      TEXT NOT NULL DEFAULT 'manual',
				note        TEXT NOT NULL DEFAULT '',
				UNIQUE (kind, from_type, from_id, to_type, to_id)
			)`,
			`CREATE INDEX IF NOT EXISTS idx_rel_to ON outcome_relations(kind, to_type, to_id)`,
			`CREATE INDEX IF NOT EXISTS idx_rel_from ON outcome_relations(kind, from_type, from_id)`,
			`CREATE INDEX IF NOT EXISTS idx_rel_created ON outcome_relations(created_at)`,
		},
	},
	{
		// Mirrors mysql v69 "dispatch-package": see that migration's comment
		// for the full rationale. Dialect differences only: MEDIUMTEXT ->
		// TEXT, DATETIME(6) -> DATETIME, BIGINT UNSIGNED AUTO_INCREMENT ->
		// INTEGER PRIMARY KEY AUTOINCREMENT.
		Version: 68,
		Name:    "dispatch-package",
		SQL: []string{
			`ALTER TABLE workunits ADD COLUMN brief TEXT`,
			`ALTER TABLE workunits ADD COLUMN claimed_at DATETIME`,
			`CREATE TABLE IF NOT EXISTS wms_deliverables (
				id             INTEGER PRIMARY KEY AUTOINCREMENT,
				entity_type    TEXT NOT NULL,
				entity_id      TEXT NOT NULL,
				agent_id       TEXT NOT NULL,
				session_id     TEXT NOT NULL,
				summary        TEXT NOT NULL,
				result         TEXT NOT NULL,
				artifact_paths TEXT,
				created_at     DATETIME NOT NULL
			)`,
			`CREATE INDEX IF NOT EXISTS idx_deliverables_entity ON wms_deliverables(entity_type, entity_id)`,
		},
	},
	{
		// Mirrors mysql v70 "roster-lifecycle": see that migration's comment
		// for the full rationale. DEFAULT CURRENT_TIMESTAMP backfills
		// existing rows at ALTER time only — the Go code always sets
		// updated_at explicitly, same contract as agent_health_gauge's.
		Version: 69,
		Name:    "roster-lifecycle",
		SQL: []string{
			`ALTER TABLE agent_roster ADD COLUMN updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP`,
			`CREATE INDEX IF NOT EXISTS idx_roster_updated ON agent_roster(updated_at)`,
		},
	},
	{
		// Mirrors mysql v71 "on-hold-abandoned" (WP9-state-model): see that
		// migration's comment for the full rationale. No schema change —
		// outcomes.status/workunits.status are unconstrained TEXT columns —
		// only the transition_rules seed. Same 28 rows both backends. Also
		// mirrors the resolution:abandoned legacy-wording UPDATE (redteam
		// finding, ruled) — see the mysql comment for the full rationale.
		Version: 70,
		Name:    "on-hold-abandoned",
		SQL: []string{
			`UPDATE tags SET description = 'Legacy (pre-v0.3.0): abandonment was recorded as status=done plus this tag. New abandonments use status=abandoned; do not apply this value going forward.'
				WHERE tag_key = 'resolution' AND tag_value = 'abandoned'`,
			`INSERT OR IGNORE INTO transition_rules (entity_type, old_status, new_status, required_role) VALUES
				('outcome',  'pending', 'on_hold',   '*'),
				('outcome',  'active',  'on_hold',   '*'),
				('outcome',  'review',  'on_hold',   '*'),
				('outcome',  'blocked', 'on_hold',   '*'),
				('outcome',  'on_hold', 'pending',   '*'),
				('outcome',  'on_hold', 'active',    '*'),
				('outcome',  'on_hold', 'review',    '*'),
				('outcome',  'on_hold', 'blocked',   '*'),
				('outcome',  'pending', 'abandoned', '*'),
				('outcome',  'active',  'abandoned', '*'),
				('outcome',  'review',  'abandoned', '*'),
				('outcome',  'blocked', 'abandoned', '*'),
				('outcome',  'on_hold', 'abandoned', '*'),
				('outcome',  'done',    'review',    '*'),
				('workunit', 'pending', 'on_hold',   '*'),
				('workunit', 'active',  'on_hold',   '*'),
				('workunit', 'review',  'on_hold',   '*'),
				('workunit', 'blocked', 'on_hold',   '*'),
				('workunit', 'on_hold', 'pending',   '*'),
				('workunit', 'on_hold', 'active',    '*'),
				('workunit', 'on_hold', 'review',    '*'),
				('workunit', 'on_hold', 'blocked',   '*'),
				('workunit', 'pending', 'abandoned', '*'),
				('workunit', 'active',  'abandoned', '*'),
				('workunit', 'review',  'abandoned', '*'),
				('workunit', 'blocked', 'abandoned', '*'),
				('workunit', 'on_hold', 'abandoned', '*'),
				('workunit', 'done',    'review',    '*')`,
		},
	},
	{
		// Mirrors mysql v72 "resolution-swept-unreviewed" (WP3-DESIGN.md
		// MINOR-1): see that migration's comment for the full rationale.
		// Vocabulary-hygiene seed, not a correctness fix — TagEntity's
		// create-on-apply behavior already makes the value work at runtime
		// with zero rows here. Same category/cardinality as this backend's
		// own 'resolution' key already carries (category='lifecycle' since
		// v14, cardinality='single' since the project-to-product migration).
		Version: 71,
		Name:    "resolution-swept-unreviewed",
		SQL: []string{
			`INSERT OR IGNORE INTO tags (tag_key, tag_value, is_seed, category, cardinality, description) VALUES
				('resolution', 'swept-unreviewed', 1, 'lifecycle', 'single', 'WorkUnit closed by the nightly wms-review-sweep timer: a wms_deliverables row existed, so the sweep closed it done rather than abandoned, but no human reviewed the result. Deliberately silent on whether the delivered work was good — only that it exists and nobody looked.')`,
		},
	},
	{
		// Mirrors mysql v73 "model-pricing" (pricing kit WP2): see that
		// migration's comment for the full rationale. Numbered 72, not 73:
		// this list has run one version behind mysql's since mysql v61
		// (gauge-session-total-cost is mysql-only), and the mirror
		// relationship is by Name, not by number. DECIMAL(12,6) per-Mtok
		// rates become REAL here (see the dialect notes above); model_key is
		// plain TEXT, whose default BINARY collation is already the
		// case-sensitive match the mysql side forces with utf8mb4_bin. Seed
		// rows come from the same frozen store.ModelPricingSeedV1 table.
		Version: 72,
		Name:    "model-pricing",
		SQL: []string{
			`CREATE TABLE IF NOT EXISTS model_pricing (
				id                      INTEGER PRIMARY KEY,
				runtime                 TEXT NOT NULL,
				match_kind              TEXT NOT NULL,
				model_key               TEXT NOT NULL,
				variant                 TEXT NOT NULL DEFAULT 'base',
				input_per_mtok          REAL NOT NULL,
				output_per_mtok         REAL NOT NULL,
				cache_read_per_mtok     REAL NOT NULL,
				cache_write_5m_per_mtok REAL NOT NULL,
				cache_write_1h_per_mtok REAL NOT NULL,
				valid_from              DATETIME NOT NULL,
				valid_to                DATETIME,
				source_url              TEXT NOT NULL,
				fetched_at              DATETIME NOT NULL,
				notes                   TEXT
			)`,
			`CREATE UNIQUE INDEX IF NOT EXISTS uq_model_pricing_key ON model_pricing(runtime, match_kind, model_key, variant, valid_from)`,
			`CREATE INDEX IF NOT EXISTS idx_model_pricing_runtime ON model_pricing(runtime, model_key)`,
		},
		Func: seedModelPricing,
	},
	{
		// Mirrors mysql v74 "cost-verification" (pricing kit WP4A): see that
		// migration's comment for the full rationale. Numbered 73 for the same
		// reason model-pricing is numbered 72. DECIMAL(12,6) USD becomes REAL
		// (see the dialect notes above) and details stays plain TEXT.
		Version: 73,
		Name:    "cost-verification",
		SQL: []string{
			`CREATE TABLE IF NOT EXISTS cost_verification (
				id           INTEGER PRIMARY KEY,
				session_id   TEXT NOT NULL,
				runtime      TEXT NOT NULL DEFAULT 'claude_code',
				hub_usd      REAL NOT NULL DEFAULT 0,
				vendor_usd   REAL NOT NULL DEFAULT 0,
				delta_usd    REAL NOT NULL DEFAULT 0,
				verdict      TEXT NOT NULL,
				converged_at DATETIME,
				evaluated_at DATETIME NOT NULL,
				details      TEXT
			)`,
			`CREATE UNIQUE INDEX IF NOT EXISTS uq_cv_session ON cost_verification(session_id, runtime)`,
			`CREATE INDEX IF NOT EXISTS idx_cv_verdict ON cost_verification(verdict)`,
			`CREATE INDEX IF NOT EXISTS idx_cv_evaluated ON cost_verification(evaluated_at)`,
		},
	},
	{
		// Mirrors mysql v75 "token-ledger-rate-id"; numbered 74 for the same
		// reason cost-verification is numbered 73.
		Version: 74,
		Name:    "token-ledger-rate-id",
		SQL: []string{
			`ALTER TABLE token_ledger ADD COLUMN rate_id INTEGER`,
			`CREATE INDEX IF NOT EXISTS idx_token_ledger_rate_id ON token_ledger (rate_id)`,
			`CREATE TABLE IF NOT EXISTS reprice_journal (
				id           INTEGER PRIMARY KEY,
				session_id   TEXT NOT NULL,
				message_id   TEXT NOT NULL,
				old_cost_usd REAL NOT NULL,
				new_cost_usd REAL NOT NULL,
				old_rate_id  INTEGER,
				new_rate_id  INTEGER,
				reason       TEXT NOT NULL,
				operator     TEXT NOT NULL,
				repriced_at  DATETIME NOT NULL
			)`,
			`CREATE INDEX IF NOT EXISTS idx_reprice_journal_session ON reprice_journal(session_id)`,
			`CREATE INDEX IF NOT EXISTS idx_reprice_journal_time ON reprice_journal(repriced_at)`,
		},
	}, {
		// Mirrors mysql v76 "embedded-fallback-sentinel"; numbered 75 for the
		// same reason token-ledger-rate-id is numbered 74.
		Version: 75,
		Name:    "embedded-fallback-sentinel",
		SQL:     []string{},
		Func:    seedEmbeddedFallbackSentinels,
	},
	{
		// Mirrors mysql v77 "roster-description"; numbered 76 for the same
		// reason embedded-fallback-sentinel is numbered 75.
		Version: 76,
		Name:    "roster-description",
		SQL: []string{
			`ALTER TABLE agent_roster ADD COLUMN description TEXT NOT NULL DEFAULT ''`,
		},
	},
	{
		// Mirrors mysql v78 "tag-key-description"; numbered 77 for the same
		// reason roster-description is numbered 76.
		Version: 77,
		Name:    "tag-key-description",
		SQL: []string{
			`ALTER TABLE tags ADD COLUMN key_description TEXT NOT NULL DEFAULT ''`,
			`UPDATE tags SET key_description = (
			    SELECT MIN(s.description) FROM tags s
			     WHERE s.tag_key = tags.tag_key AND s.tag_value = '' AND s.description <> '')
			 WHERE key_description = ''
			   AND EXISTS (SELECT 1 FROM tags s
			                WHERE s.tag_key = tags.tag_key AND s.tag_value = '' AND s.description <> '')`,
			`UPDATE tags SET key_description = 'The ongoing product or area of work. Primary aggregation axis.' WHERE tag_key = 'product' AND key_description = ''`,
			`UPDATE tags SET key_description = 'The specific feature being built.' WHERE tag_key = 'feature' AND key_description = ''`,
			`UPDATE tags SET key_description = 'The specific bug being fixed.' WHERE tag_key = 'bug' AND key_description = ''`,
			`UPDATE tags SET key_description = 'Subsystem within a product (e.g. networking, harness, ui).' WHERE tag_key = 'component' AND key_description = ''`,
			`UPDATE tags SET key_description = 'Urgency: p0=critical, p1=high, p2=normal, p3=low.' WHERE tag_key = 'priority' AND key_description = ''`,
			`UPDATE tags SET key_description = 'Version or milestone being targeted (semver or milestone slug).' WHERE tag_key = 'product-version' AND key_description = ''`,
			`UPDATE tags SET key_description = 'Current lifecycle phase of an entity.' WHERE tag_key = 'phase' AND key_description = ''`,
			`UPDATE tags SET key_description = 'Nature of the work being done.' WHERE tag_key = 'work-type' AND key_description = ''`,
			`UPDATE tags SET key_description = 'Carries "achieved" on a done entity. "abandoned" is a legacy value written before v0.3.0 (abandonment is now the abandoned status).' WHERE tag_key = 'resolution' AND key_description = ''`,
			`UPDATE tags SET key_description = 'Archival marker for entities that are no longer active.' WHERE tag_key = 'lifecycle' AND key_description = ''`,
		},
	},
	{
		// Mirrors mysql v79 "blank-auto-team-names" (see its comment for the
		// provenance and the restore-path purpose): blank harness auto team
		// names ("session-" + exactly 8 lowercase hex) in agent_roster and
		// sessions, journalling each blanked value first. GLOB is anchored and
		// case-sensitive, matching store.IsAutoTeamName. Unlike mysql v79 it
		// leaves a trailing-newline value alone (GLOB is a whole-string match;
		// pinned as r-newline in migrate_v78_test.go).
		Version: 78,
		Name:    "blank-auto-team-names",
		SQL: []string{
			`CREATE TABLE IF NOT EXISTS team_name_cleanup_journal (
				id            INTEGER PRIMARY KEY AUTOINCREMENT,
				source_table  TEXT NOT NULL,
				session_id    TEXT,
				agent_name    TEXT NOT NULL DEFAULT '',
				roster_id     TEXT,
				old_team_name TEXT NOT NULL,
				cleaned_at    TEXT NOT NULL
			)`,
			`INSERT INTO team_name_cleanup_journal (source_table, session_id, agent_name, roster_id, old_team_name, cleaned_at)
			 SELECT 'agent_roster', session_id, agent_name, roster_id, team_name, strftime('%Y-%m-%dT%H:%M:%fZ','now')
			   FROM agent_roster WHERE team_name GLOB 'session-[0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f]'`,
			`INSERT INTO team_name_cleanup_journal (source_table, session_id, agent_name, roster_id, old_team_name, cleaned_at)
			 SELECT 'sessions', session_id, agent_name, NULL, team_name, strftime('%Y-%m-%dT%H:%M:%fZ','now')
			   FROM sessions WHERE team_name GLOB 'session-[0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f]'`,
			`UPDATE agent_roster SET team_name = '' WHERE team_name GLOB 'session-[0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f]'`,
			`UPDATE sessions SET team_name = '' WHERE team_name GLOB 'session-[0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f]'`,
		},
	},
	{
		// Mirrors mysql v80 "outcome-closure" (WP7, R2/R7): see that migration's
		// comment. The old table is renamed to archived_v3_outcome_true_cost_rollup,
		// not dropped. SQLite keeps the idx_tcr_* index names on the renamed table;
		// nothing reads them.
		Version: 79,
		Name:    "outcome-closure",
		SQL: []string{
			`CREATE TABLE IF NOT EXISTS outcome_closure (
				anchor      TEXT NOT NULL,
				node        TEXT NOT NULL,
				depth       INTEGER NOT NULL,
				pure_dag    INTEGER NOT NULL,
				dag_depth   INTEGER,
				any_rework  INTEGER NOT NULL,
				rework_hops INTEGER NOT NULL DEFAULT 0,
				PRIMARY KEY (anchor, node)
			)`,
			`CREATE INDEX IF NOT EXISTS idx_oc_node ON outcome_closure(node)`,
			`CREATE INDEX IF NOT EXISTS idx_oc_anchor_pure ON outcome_closure(anchor, pure_dag)`,
			`DROP TABLE IF EXISTS outcome_true_cost_rollup_new`,
			`DROP TABLE IF EXISTS outcome_true_cost_rollup_old`,
		},
		Func: archiveOutcomeTrueCostRollup,
	},
	{
		Version: 80,
		Name:    "roster-backend",
		SQL: []string{
			`ALTER TABLE agent_roster ADD COLUMN backend TEXT NOT NULL DEFAULT ''`,
		},
	},
	{
		Version: 81,
		Name:    "gauge-context-breakdown",
		SQL: []string{
			`ALTER TABLE agent_health_gauge
				ADD COLUMN context_breakdown_json TEXT DEFAULT NULL`,
		},
	},
	{
		Version: 82,
		Name:    "gauge-tool-counts-scope",
		SQL: []string{
			`ALTER TABLE agent_health_gauge
				ADD COLUMN tool_counts_scope TEXT NOT NULL DEFAULT ''`,
			// Parity with mysql v83: every count stored before the column was
			// the Prometheus host+agent_name aggregate.
			`UPDATE agent_health_gauge SET tool_counts_scope = 'host'
				WHERE tool_call_counts_json IS NOT NULL`,
		},
	},
	{
		// Mirrors mysql v84 "model-pricing-2026-12" (numbered one lower, see v72).
		Version: 83,
		Name:    "model-pricing-2026-12",
		SQL:     []string{},
		Func:    seedModelPricingV2,
	},
}
