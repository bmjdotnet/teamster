package mysql

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"strings"
	"time"
)

// migrations is the ordered list of DDL statements that bring a database
// schema to current. Each entry has a stable integer version that is
// recorded in the schema_version table after successful application.
//
// The DDL mirrors the SQLite schema in github.com/bmjdotnet/teamster/internal/
// wms/sqlite + the V3 additions for sessions and activity_events. Where
// SQLite uses TEXT for IDs and CHECK constraints for enums, MySQL uses
// VARCHAR(64) and ENUM. Timestamps are DATETIME(6) UTC; the Go code always
// writes time.Now.UTC values (no DDL DEFAULT clauses on timestamps) so both
// backends round-trip identically (SPEC §6.3).
//
// Portable-SQL vs dialect-Func audit (04-migrations.md "Portable vs dialect
// steps"): of the 47 steps below, 44 are pure Stmts (portable-ish DDL/DML —
// not yet run through a DDL-normalization pass, but structurally the kind of
// CREATE TABLE/ADD COLUMN/CREATE INDEX/UPDATE a second backend's Migrator
// could re-express) and 3 set Func because they need Go logic a portable SQL
// statement can't express: v16 (backfillV1ToV3, the v1→v3 entity transform),
// v23 (backfillWmsIntervals, the event-records/focus-intervals unify with
// MySQL-specific window functions), and v27 (mergeProjectToProduct, a
// conditional merge-or-rename requiring row-by-row branching plus one
// portable Stmts block for its accompanying tag seeds). That is a ~94/6
// split, higher-portable than 04-migrations.md's ~80/20 estimate — this
// migration list happens to be DDL-heavy with few dialect-specific backfills.
// Per that doc, the 3 Func steps are not forced into portable SQL; a future
// second backend implements them natively.
var migrations = []migrationStep{
	{
		Version: 1,
		Name:    "wms-core",
		Stmts: []string{
			`CREATE TABLE IF NOT EXISTS projects (
				id             VARCHAR(64)  NOT NULL PRIMARY KEY,
				name           VARCHAR(255) NOT NULL,
				team_id        VARCHAR(64)  NOT NULL,
				description    TEXT         NOT NULL,
				status         ENUM('planning','active','blocked','complete','archived') NOT NULL DEFAULT 'planning',
				focus          VARCHAR(255) NOT NULL DEFAULT '',
				origin_host    VARCHAR(128) NOT NULL DEFAULT '',
				origin_session VARCHAR(64)  NOT NULL DEFAULT '',
				origin_agent   VARCHAR(64)  NOT NULL DEFAULT '',
				created_at     DATETIME(6)  NOT NULL,
				updated_at     DATETIME(6)  NOT NULL,
				INDEX idx_projects_team (team_id)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
			`CREATE TABLE IF NOT EXISTS goals (
				id             VARCHAR(64)  NOT NULL PRIMARY KEY,
				title          VARCHAR(255) NOT NULL,
				project_id     VARCHAR(64)  NOT NULL,
				description    TEXT         NOT NULL,
				status         ENUM('open','active','blocked','achieved','abandoned') NOT NULL DEFAULT 'open',
				focus          VARCHAR(255) NOT NULL DEFAULT '',
				origin_host    VARCHAR(128) NOT NULL DEFAULT '',
				origin_session VARCHAR(64)  NOT NULL DEFAULT '',
				origin_agent   VARCHAR(64)  NOT NULL DEFAULT '',
				created_at     DATETIME(6)  NOT NULL,
				updated_at     DATETIME(6)  NOT NULL,
				INDEX idx_goals_project (project_id)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
			`CREATE TABLE IF NOT EXISTS tasks (
				id             VARCHAR(64)  NOT NULL PRIMARY KEY,
				title          VARCHAR(255) NOT NULL,
				goal_id        VARCHAR(64)  NOT NULL DEFAULT '',
				squad_id       VARCHAR(64)  NOT NULL DEFAULT '',
				description    TEXT         NOT NULL,
				status         ENUM('pending','active','blocked','review','complete') NOT NULL DEFAULT 'pending',
				prior_status   VARCHAR(32)  NOT NULL DEFAULT '',
				focus          VARCHAR(255) NOT NULL DEFAULT '',
				origin_host    VARCHAR(128) NOT NULL DEFAULT '',
				origin_session VARCHAR(64)  NOT NULL DEFAULT '',
				origin_agent   VARCHAR(64)  NOT NULL DEFAULT '',
				created_at     DATETIME(6)  NOT NULL,
				updated_at     DATETIME(6)  NOT NULL,
				INDEX idx_tasks_goal (goal_id)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
			`CREATE TABLE IF NOT EXISTS work_items (
				id             VARCHAR(64)  NOT NULL PRIMARY KEY,
				title          VARCHAR(255) NOT NULL,
				task_id        VARCHAR(64)  NOT NULL,
				agent_id       VARCHAR(64)  NOT NULL DEFAULT '',
				description    TEXT         NOT NULL,
				status         ENUM('pending','assigned','active','review','complete','blocked') NOT NULL DEFAULT 'pending',
				prior_status   VARCHAR(32)  NOT NULL DEFAULT '',
				output         TEXT         NOT NULL,
				origin_host    VARCHAR(128) NOT NULL DEFAULT '',
				origin_session VARCHAR(64)  NOT NULL DEFAULT '',
				origin_agent   VARCHAR(64)  NOT NULL DEFAULT '',
				created_at     DATETIME(6)  NOT NULL,
				updated_at     DATETIME(6)  NOT NULL,
				INDEX idx_work_items_task (task_id)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
			`CREATE TABLE IF NOT EXISTS work_dependencies (
				blocker_id   VARCHAR(64) NOT NULL,
				blocked_id   VARCHAR(64) NOT NULL,
				blocker_type VARCHAR(32) NOT NULL,
				blocked_type VARCHAR(32) NOT NULL,
				created_at   DATETIME(6) NOT NULL,
				PRIMARY KEY (blocker_id, blocked_id),
				INDEX idx_deps_blocked (blocked_id)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		},
	},
	{
		Version: 3,
		Name:    "sessions-activity",
		Stmts: []string{
			`CREATE TABLE IF NOT EXISTS sessions (
				session_id  VARCHAR(64)  NOT NULL,
				agent_name  VARCHAR(64)  NOT NULL DEFAULT '',
				host        VARCHAR(128) NOT NULL DEFAULT '',
				team_name   VARCHAR(64)  NOT NULL DEFAULT '',
				project_id  VARCHAR(64)  NOT NULL DEFAULT '',
				goal_id     VARCHAR(64)  NOT NULL DEFAULT '',
				task_id     VARCHAR(64)  NOT NULL DEFAULT '',
				workitem_id VARCHAR(64)  NOT NULL DEFAULT '',
				focus       VARCHAR(255) NOT NULL DEFAULT '',
				first_seen  DATETIME(6)  NOT NULL,
				last_seen   DATETIME(6)  NOT NULL,
				status      ENUM('active','idle','closed') NOT NULL DEFAULT 'active',
				PRIMARY KEY (session_id, agent_name),
				INDEX idx_sessions_host (host),
				INDEX idx_sessions_team (team_name),
				INDEX idx_sessions_last_seen (last_seen)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
			`CREATE TABLE IF NOT EXISTS activity_events (
				id          BIGINT       NOT NULL AUTO_INCREMENT PRIMARY KEY,
				session_id  VARCHAR(64)  NOT NULL,
				agent_name  VARCHAR(64)  NOT NULL DEFAULT '',
				host        VARCHAR(128) NOT NULL DEFAULT '',
				tag         VARCHAR(16)  NOT NULL,
				display     TEXT         NOT NULL,
				focus       VARCHAR(255) NOT NULL DEFAULT '',
				timestamp   DATETIME(6)  NOT NULL,
				INDEX idx_activity_pair_time (session_id, agent_name, timestamp),
				INDEX idx_activity_time (timestamp),
				CONSTRAINT fk_activity_session FOREIGN KEY (session_id, agent_name)
					REFERENCES sessions(session_id, agent_name) ON DELETE CASCADE
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		},
	},
	{
		Version: 4,
		Name:    "transition-rules",
		Stmts: []string{
			`CREATE TABLE IF NOT EXISTS transition_rules (
				entity_type   VARCHAR(32) NOT NULL,
				old_status    VARCHAR(32) NOT NULL,
				new_status    VARCHAR(32) NOT NULL,
				required_role VARCHAR(64) NOT NULL DEFAULT '*',
				PRIMARY KEY (entity_type, old_status, new_status, required_role)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		},
	},
	{
		Version: 5,
		Name:    "wms-journal",
		Stmts: []string{
			`CREATE TABLE IF NOT EXISTS wms_journal (
				id           BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
				entity_type  VARCHAR(32)  NOT NULL,
				entity_id    VARCHAR(128) NOT NULL,
				field        VARCHAR(64)  NOT NULL,
				old_value    TEXT,
				new_value    TEXT,
				agent_id     VARCHAR(128),
				host         VARCHAR(128),
				session_id   VARCHAR(128),
				notes        TEXT,
				created_at   DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
				PRIMARY KEY (id),
				INDEX idx_entity (entity_type, entity_id)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		},
	},
	{
		Version: 6,
		Name:    "cost-columns",
		Stmts: []string{
			`ALTER TABLE work_items ADD COLUMN cost_details TEXT NOT NULL`,
			`UPDATE work_items SET cost_details = '{}' WHERE cost_details = ''`,
			`ALTER TABLE work_items ADD COLUMN usage_details TEXT NOT NULL`,
			`UPDATE work_items SET usage_details = '{}' WHERE usage_details = ''`,
			`ALTER TABLE tasks ADD COLUMN cost_details TEXT NOT NULL`,
			`UPDATE tasks SET cost_details = '{}' WHERE cost_details = ''`,
			`ALTER TABLE tasks ADD COLUMN usage_details TEXT NOT NULL`,
			`UPDATE tasks SET usage_details = '{}' WHERE usage_details = ''`,
		},
	},
	{
		Version: 7,
		Name:    "plane-sync",
		Stmts: []string{
			`CREATE TABLE IF NOT EXISTS plane_sync (
				plane_id        VARCHAR(255) NOT NULL,
				plane_type      VARCHAR(64)  NOT NULL,
				wms_entity_type VARCHAR(32)  NOT NULL,
				wms_entity_id   VARCHAR(64)  NOT NULL,
				last_sync       DATETIME(6),
				sync_source     VARCHAR(16)  NOT NULL DEFAULT 'plane',
				PRIMARY KEY (plane_id, plane_type),
				INDEX idx_plane_sync_wms (wms_entity_type, wms_entity_id)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		},
	},
	{
		Version: 8,
		Name:    "plane-sync-project-id",
		Stmts: []string{
			`ALTER TABLE plane_sync ADD COLUMN plane_project_id VARCHAR(255) NOT NULL DEFAULT ''`,
		},
	},
	{
		Version: 9,
		Name:    "event-records",
		Stmts: []string{
			`CREATE TABLE IF NOT EXISTS wms_event_records (
				id          BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
				entity_type VARCHAR(32)  NOT NULL,
				entity_id   VARCHAR(128) NOT NULL,
				state       VARCHAR(32)  NOT NULL,
				started_at  DATETIME(6)  NOT NULL,
				ended_at    DATETIME(6)  NULL,
				duration_ms BIGINT       NULL,
				session_id  VARCHAR(64)  NOT NULL DEFAULT '',
				agent_name  VARCHAR(64)  NOT NULL DEFAULT '',
				host        VARCHAR(128) NOT NULL DEFAULT '',
				PRIMARY KEY (id),
				UNIQUE INDEX uq_open (entity_type, entity_id, ended_at),
				INDEX idx_entity_time (entity_type, entity_id, started_at),
				INDEX idx_started_ended (started_at, ended_at),
				INDEX idx_ended_started (ended_at, started_at),
				INDEX idx_duration (duration_ms)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
			`INSERT INTO wms_event_records (entity_type, entity_id, state, started_at)
			 SELECT 'project', id, status, UTC_TIMESTAMP(6) FROM projects`,
			`INSERT INTO wms_event_records (entity_type, entity_id, state, started_at)
			 SELECT 'goal', id, status, UTC_TIMESTAMP(6) FROM goals`,
			`INSERT INTO wms_event_records (entity_type, entity_id, state, started_at)
			 SELECT 'task', id, status, UTC_TIMESTAMP(6) FROM tasks`,
			`INSERT INTO wms_event_records (entity_type, entity_id, state, started_at)
			 SELECT 'workitem', id, status, UTC_TIMESTAMP(6) FROM work_items`,
		},
	},
	{
		Version: 10,
		Name:    "token-ledger",
		Stmts: []string{
			`CREATE TABLE IF NOT EXISTS token_ledger (
				id                 BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
				session_id         VARCHAR(64)     NOT NULL,
				agent_name         VARCHAR(64)     NOT NULL DEFAULT '',
				host               VARCHAR(128)    NOT NULL DEFAULT '',
				model              VARCHAR(128)    NOT NULL DEFAULT '',
				input_tokens       BIGINT UNSIGNED NOT NULL DEFAULT 0,
				output_tokens      BIGINT UNSIGNED NOT NULL DEFAULT 0,
				cache_read_tokens  BIGINT UNSIGNED NOT NULL DEFAULT 0,
				cache_write_tokens BIGINT UNSIGNED NOT NULL DEFAULT 0,
				cost_usd           DECIMAL(12,6)   NOT NULL DEFAULT 0,
				timestamp          DATETIME(6)     NOT NULL,
				PRIMARY KEY (id),
				INDEX idx_token_session (session_id),
				INDEX idx_token_agent (agent_name),
				INDEX idx_token_model (model),
				INDEX idx_token_time (timestamp),
				INDEX idx_token_agent_time (agent_name, timestamp)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		},
	},
	{
		Version: 11,
		Name:    "token-ledger-telemetry",
		Stmts: []string{
			`ALTER TABLE token_ledger
				ADD COLUMN message_id     VARCHAR(128)    NOT NULL DEFAULT '' AFTER session_id,
				ADD COLUMN cache_write_1h BIGINT UNSIGNED NOT NULL DEFAULT 0 AFTER cache_write_tokens,
				ADD COLUMN cache_write_5m BIGINT UNSIGNED NOT NULL DEFAULT 0 AFTER cache_write_1h,
				ADD COLUMN n_text         SMALLINT UNSIGNED NOT NULL DEFAULT 0 AFTER cache_write_5m,
				ADD COLUMN n_tool_use     SMALLINT UNSIGNED NOT NULL DEFAULT 0 AFTER n_text,
				ADD COLUMN n_thinking     SMALLINT UNSIGNED NOT NULL DEFAULT 0 AFTER n_tool_use,
				ADD COLUMN total_input    BIGINT UNSIGNED NOT NULL DEFAULT 0 AFTER n_thinking,
				ADD COLUMN stop_reason    VARCHAR(32)     NOT NULL DEFAULT '' AFTER total_input,
				ADD COLUMN service_tier   VARCHAR(32)     NOT NULL DEFAULT '' AFTER stop_reason,
				ADD COLUMN speed          VARCHAR(32)     NOT NULL DEFAULT '' AFTER service_tier`,
			`UPDATE token_ledger SET message_id = CONCAT('legacy-', id) WHERE message_id = ''`,
			`ALTER TABLE token_ledger
				ADD UNIQUE INDEX uq_message (message_id),
				ADD INDEX idx_token_total_input (session_id, total_input)`,
			`CREATE EVENT IF NOT EXISTS prune_token_ledger
				ON SCHEDULE EVERY 1 DAY
				STARTS CURRENT_TIMESTAMP
				DO DELETE FROM token_ledger WHERE timestamp < DATE_SUB(UTC_TIMESTAMP(), INTERVAL 6 MONTH)`,
		},
	},
	{
		// attribution-spine: the two-source-join attribution model. token_ledger
		// (Record) stays the immutable per-message fact table; these tables are
		// the Associate + Aggregate layers plus the tag faceting dimension.
		// Per-agent identity now arrives directly on token_ledger rows (the
		// scraper stamps agent_name from subagent files), so there is no separate
		// message_attribution bridge — the ledger row IS the message→agent fact.
		Version: 12,
		Name:    "attribution-spine",
		Stmts: []string{
			// agent_focus_intervals: append-only history of what each agent was
			// focused on over time. Replaces the last-write-wins single task_id
			// column on sessions; lets the allocator ask "what was @spine working
			// on at time T?". One open interval (ended_at NULL) per focus.
			`CREATE TABLE IF NOT EXISTS agent_focus_intervals (
				id          BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
				session_id  VARCHAR(64)  NOT NULL,
				agent_name  VARCHAR(64)  NOT NULL DEFAULT '',
				entity_type VARCHAR(32)  NOT NULL,
				entity_id   VARCHAR(128) NOT NULL,
				started_at  DATETIME(6)  NOT NULL,
				ended_at    DATETIME(6)  NULL,
				PRIMARY KEY (id),
				INDEX idx_afi_lookup (session_id, agent_name, started_at),
				INDEX idx_afi_open (session_id, agent_name, ended_at)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
			// usage_attribution: the Associate layer. Maps each costed message
			// (token_ledger.message_id) to one or more entities with weights that
			// sum to exactly 1.0 per message_id (an explicit unallocated row makes
			// up any remainder). This single SUM(weight)=1 invariant is what makes
			// the old cost_details 163% overcount structurally impossible.
			`CREATE TABLE IF NOT EXISTS usage_attribution (
				message_id   VARCHAR(128) NOT NULL,
				entity_type  VARCHAR(32)  NOT NULL DEFAULT '',
				entity_id    VARCHAR(128) NOT NULL DEFAULT '',
				weight       DECIMAL(6,5) NOT NULL,
				method       VARCHAR(32)  NOT NULL,
				computed_at  DATETIME(6)  NOT NULL,
				PRIMARY KEY (message_id, entity_type, entity_id),
				INDEX idx_ua_entity (entity_type, entity_id),
				INDEX idx_ua_method (method)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
			// tags: key:value faceting dimension. Progress/rework/phase/work-type
			// are tags here, NOT the rigid WMS state machine. is_seed marks the
			// shipped starter classifiers so a reset can restore them without
			// nuking operator-defined tags.
			`CREATE TABLE IF NOT EXISTS tags (
				id          BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
				tag_key     VARCHAR(64)  NOT NULL,
				tag_value   VARCHAR(128) NOT NULL,
				is_seed     TINYINT(1)   NOT NULL DEFAULT 0,
				description VARCHAR(255) NOT NULL DEFAULT '',
				PRIMARY KEY (id),
				UNIQUE KEY uq_tag (tag_key, tag_value),
				INDEX idx_tag_key (tag_key)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
			// entity_tags: M:N between WMS entities and tags. DAG inheritance
			// (a goal tag flowing to its tasks) is resolved at READ time in the
			// rollup/view, never written here — so changing a parent tag does not
			// require re-tagging children.
			`CREATE TABLE IF NOT EXISTS entity_tags (
				entity_type VARCHAR(32)  NOT NULL,
				entity_id   VARCHAR(128) NOT NULL,
				tag_id      BIGINT UNSIGNED NOT NULL,
				source      VARCHAR(16)  NOT NULL DEFAULT 'manual',
				applied_at  DATETIME(6)  NOT NULL,
				PRIMARY KEY (entity_type, entity_id, tag_id),
				INDEX idx_et_tag (tag_id),
				INDEX idx_et_entity (entity_type, entity_id),
				CONSTRAINT fk_et_tag FOREIGN KEY (tag_id) REFERENCES tags(id) ON DELETE CASCADE
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
			// cost_rollup: the Aggregate layer. Denormalized per-day/entity/agent/
			// model cost = SUM(token_ledger.cost_usd * usage_attribution.weight),
			// fully recomputable from the source tables. The unallocated bucket
			// appears as entity_type='' / entity_id=''. Tag facets join at query
			// time, NOT baked here.
			`CREATE TABLE IF NOT EXISTS cost_rollup (
				bucket_day  DATE         NOT NULL,
				entity_type VARCHAR(32)  NOT NULL DEFAULT '',
				entity_id   VARCHAR(128) NOT NULL DEFAULT '',
				agent_name  VARCHAR(64)  NOT NULL DEFAULT '',
				model       VARCHAR(128) NOT NULL DEFAULT '',
				tokens      BIGINT UNSIGNED NOT NULL DEFAULT 0,
				cost_usd    DECIMAL(14,6) NOT NULL DEFAULT 0,
				PRIMARY KEY (bucket_day, entity_type, entity_id, agent_name, model),
				INDEX idx_cr_entity (entity_type, entity_id),
				INDEX idx_cr_agent (agent_name)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
			// session_reconciliation: the OTel↔ledger join result, one row per
			// session. divergence_usd = otel - ledger; a materially positive value
			// is the data-quality alarm (pricing gap, scraper failure, un-ingested
			// subagents). Written by the rollup job; read by dashboards.
			`CREATE TABLE IF NOT EXISTS session_reconciliation (
				session_id      VARCHAR(64)   NOT NULL,
				otel_cost_usd   DECIMAL(14,6) NOT NULL DEFAULT 0,
				ledger_cost_usd DECIMAL(14,6) NOT NULL DEFAULT 0,
				divergence_usd  DECIMAL(14,6) NOT NULL DEFAULT 0,
				computed_at     DATETIME(6)   NOT NULL,
				PRIMARY KEY (session_id),
				INDEX idx_sr_divergence (divergence_usd)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
			// Seed classifier rows (is_seed=1). The starter set; operators add
			// their own keys and values freely.
			`INSERT IGNORE INTO tags (tag_key, tag_value, is_seed, description) VALUES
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
		Version: 13,
		Name:    "wms-v2-entities",
		Stmts: []string{
			// 1. New tables
			`CREATE TABLE IF NOT EXISTS outcomes (
				id             VARCHAR(64)  NOT NULL PRIMARY KEY,
				title          VARCHAR(255) NOT NULL,
				description    TEXT         NOT NULL,
				status         VARCHAR(32)  NOT NULL DEFAULT 'pending',
				prior_status   VARCHAR(32)  NOT NULL DEFAULT '',
				focus          VARCHAR(255) NOT NULL DEFAULT '',
				origin_host    VARCHAR(128) NOT NULL DEFAULT '',
				origin_session VARCHAR(64)  NOT NULL DEFAULT '',
				origin_agent   VARCHAR(64)  NOT NULL DEFAULT '',
				created_at     DATETIME(6)  NOT NULL,
				updated_at     DATETIME(6)  NOT NULL,
				INDEX idx_outcomes_status (status)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,

			`CREATE TABLE IF NOT EXISTS outcome_edges (
				parent_id VARCHAR(64) NOT NULL,
				child_id  VARCHAR(64) NOT NULL,
				PRIMARY KEY (parent_id, child_id),
				INDEX idx_oe_child (child_id),
				CONSTRAINT fk_oe_parent FOREIGN KEY (parent_id) REFERENCES outcomes(id),
				CONSTRAINT fk_oe_child  FOREIGN KEY (child_id)  REFERENCES outcomes(id)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,

			`CREATE TABLE IF NOT EXISTS workunits (
				id             VARCHAR(64)  NOT NULL PRIMARY KEY,
				outcome_id     VARCHAR(64)  NOT NULL,
				title          VARCHAR(255) NOT NULL,
				description    TEXT         NOT NULL,
				status         VARCHAR(32)  NOT NULL DEFAULT 'pending',
				prior_status   VARCHAR(32)  NOT NULL DEFAULT '',
				agent_id       VARCHAR(64)  NOT NULL DEFAULT '',
				focus          VARCHAR(255) NOT NULL DEFAULT '',
				origin_host    VARCHAR(128) NOT NULL DEFAULT '',
				origin_session VARCHAR(64)  NOT NULL DEFAULT '',
				origin_agent   VARCHAR(64)  NOT NULL DEFAULT '',
				created_at     DATETIME(6)  NOT NULL,
				updated_at     DATETIME(6)  NOT NULL,
				INDEX idx_wu_outcome (outcome_id),
				INDEX idx_wu_agent (agent_id),
				INDEX idx_wu_status (status),
				CONSTRAINT fk_wu_outcome FOREIGN KEY (outcome_id) REFERENCES outcomes(id)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,

			`CREATE TABLE IF NOT EXISTS entity_dependencies (
				blocker_type VARCHAR(32) NOT NULL,
				blocker_id   VARCHAR(64) NOT NULL,
				blocked_type VARCHAR(32) NOT NULL,
				blocked_id   VARCHAR(64) NOT NULL,
				created_at   DATETIME(6) NOT NULL,
				PRIMARY KEY (blocker_type, blocker_id, blocked_type, blocked_id),
				INDEX idx_ed_blocked (blocked_type, blocked_id)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,

			// 2. Seed tags for v2 classification
			`INSERT IGNORE INTO tags (tag_key, tag_value, is_seed, description) VALUES
				('scope', 'strategic', 1, 'High-level initiative or program of work. Apply to outcomes that group other outcomes — the equivalent of a v1 Project.'),
				('scope', 'tactical', 1, 'Concrete measurable result within a strategic outcome. Apply to outcomes that directly parent work units — the equivalent of a v1 Goal.'),
				('resolution', 'achieved', 1, 'Outcome completed successfully. Apply when an outcome reaches done and the objective was met.'),
				('resolution', 'abandoned', 1, 'Outcome deliberately dropped. Apply when an outcome reaches done but the objective was not pursued to completion.'),
				('lifecycle', 'archived', 1, 'Entity is no longer active but retained for historical reference. Apply instead of deleting.')`,

			// 3. Transition rules: replace v1 with v2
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
		// Func: nil for now — backfill is Phase 4
	},
	{
		// tag-categories: split the flat tag vocabulary into two behavior
		// classes. 'context' (durable metadata, inherited down the DAG at read
		// time) is the DEFAULT — every operator-defined key is a context tag.
		// 'lifecycle' (execution tracking, per-entity, engine-managed) is a
		// closed seeded set. VARCHAR not ENUM so a third class needs no DDL.
		Version: 14,
		Name:    "tag-categories",
		Stmts: []string{
			`ALTER TABLE tags ADD COLUMN category VARCHAR(32) NOT NULL DEFAULT 'context'`,
			`UPDATE tags SET category = 'lifecycle'
				WHERE tag_key IN ('phase', 'work-type', 'resolution', 'lifecycle')`,
			// Drop the stale 'progress' analytic mirror. Delete bindings first,
			// then the vocabulary; fk_et_tag is ON DELETE CASCADE so the second
			// delete would clear bindings too, but being explicit is order-safe.
			`DELETE FROM entity_tags WHERE tag_id IN (SELECT id FROM tags WHERE tag_key = 'progress')`,
			`DELETE FROM tags WHERE tag_key = 'progress'`,
			// Add the 'project' and 'team' context seeds. Empty tag_value is the
			// vocabulary stub; create-on-apply fills real values on first use.
			`INSERT IGNORE INTO tags (tag_key, tag_value, is_seed, category, description) VALUES
				('project', '', 1, 'context', 'Which project this work belongs to. Create values on first use.'),
				('team', '', 1, 'context', 'Which team is working on this. Auto-set from TeamCreate.')`,
		},
	},
	{
		// worktype-lifecycle-seeds: the classifier applies work-type=test and
		// work-type=docs (classifier.go rules 3 and 4), but neither was in the
		// v12 work-type seed set, so create-on-apply inserts them with the v14
		// DEFAULT category 'context' — a single tag_key spanning two categories,
		// while every other work-type value is 'lifecycle'. Seed both as
		// 'lifecycle' for fresh installs AND correct any row a prior classifier
		// run already created as 'context' (B2 is live; deployed DBs may hold them).
		Version: 15,
		Name:    "worktype-lifecycle-seeds",
		Stmts: []string{
			`INSERT IGNORE INTO tags (tag_key, tag_value, is_seed, category, description) VALUES
				('work-type', 'test', 1, 'lifecycle', 'Verification work: writing or running tests, exercising behavior to confirm correctness. Output is confidence, not new product behavior.'),
				('work-type', 'docs', 1, 'lifecycle', 'Documentation work: writing/updating docs, specs, comments. Output is prose, not code.')`,
			`UPDATE tags SET category = 'lifecycle'
				WHERE tag_key = 'work-type' AND tag_value IN ('test', 'docs')`,
		},
	},
	{
		// v1→v3 backfill: preserve existing v1 entities as v3 Outcomes/WorkUnits.
		// Project→Outcome(scope:strategic, project:<name>), Goal→Outcome(scope:
		// tactical, parent=project's outcome via outcome_edges), Task→WorkUnit
		// (outcome_id=goal's outcome). WorkItems are absorbed into their task's
		// WorkUnit (their tags/events/journal re-pointed to wu-<task.id>). Carries
		// status (mapped) and re-points entity_tags / wms_event_records /
		// wms_journal / work_dependencies(→entity_dependencies). Pure Go transform
		// in one transaction; idempotent (INSERT IGNORE + a no-op guard). The v1
		// tables are NOT touched here — the rename/cleanup is a later migration.
		Version: 16,
		Name:    "v1-to-v3-backfill",
		Func:    backfillV1ToV3,
	},
	{
		// v1-rename: archive the v1 base tables under archived_v1_* prefix.
		// RENAME TABLE is reversible at the DB level:
		//   RENAME TABLE archived_v1_projects TO projects (etc.)
		// restores the original layout. Operator sign-off: Plane integration
		// dropped 2026-06-02; v1 CRUD removed atomically in this same batch —
		// no live code reader points at these table names after this migration.
		// plane_sync is archived here too: the Plane webhook path is removed.
		Version: 17,
		Name:    "v1-rename",
		Stmts: []string{
			`RENAME TABLE projects          TO archived_v1_projects`,
			`RENAME TABLE goals             TO archived_v1_goals`,
			`RENAME TABLE tasks             TO archived_v1_tasks`,
			`RENAME TABLE work_items        TO archived_v1_work_items`,
			`RENAME TABLE work_dependencies TO archived_v1_work_dependencies`,
			`RENAME TABLE plane_sync        TO archived_v1_plane_sync`,
		},
	},
	{
		// tag-vocab-prune: shrink the work-item DECLARED vocabulary and add
		// per-key cardinality. Two changes, both NON-DESTRUCTIVE:
		//
		//   1. Add the `cardinality` column ('single' | 'multi'). It records
		//      whether a key holds one value per entity (project, priority) or
		//      many (work-type: feature + experiment). Default 'multi' so storage
		//      keeps its existing multi-value behavior; the single-value rule is a
		//      write-guard in TagEntity, never a schema constraint.
		//   2. DEMOTE the pruned keys (scope, team, release) by clearing is_seed,
		//      NOT deleting them. Per the v17 archived_v1_* / RENAME-not-drop
		//      precedent, this is reversible: re-listing a key in the yaml `tags:`
		//      vocabulary (or DefineTag) re-promotes it. Existing entity_tags
		//      bindings are left completely untouched — demoting a seed must never
		//      orphan an operator's tagged work. The backfill's scope:strategic/
		//      tactical writes (v1->v3 provenance) are intentionally NOT touched.
		Version: 18,
		Name:    "tag-vocab-prune",
		Stmts: []string{
			`ALTER TABLE tags ADD COLUMN cardinality VARCHAR(8) NOT NULL DEFAULT 'multi'`,
			`UPDATE tags SET cardinality = 'single' WHERE tag_key IN ('project', 'priority')`,
			`UPDATE tags SET is_seed = 0 WHERE tag_key IN ('scope', 'team', 'release')`,
		},
	},
	{
		// interval-phase-column: put a single-valued phase ON the interval row so
		// cost-by-phase (v20) has a conserved phase to group on. Additive and
		// reversible (drop the columns). NO data backfill — no historical phase is
		// invented; phase is NULL until declared (or, in B4, classifier-derived).
		//   phase        NULL = "not yet classified".
		//   phase_source {'declared','classifier',''} — declared wins (the
		//                UpdateEventRecordPhase WHERE guard enforces precedence).
		//   assembled_at the async watermark (B4 classifier uses it; present now so
		//                the column set is stable and v20 doesn't re-ALTER).
		Version: 19,
		Name:    "interval-phase-column",
		Stmts: []string{
			`ALTER TABLE wms_event_records
				ADD COLUMN phase        VARCHAR(32)  NULL,
				ADD COLUMN phase_source VARCHAR(16)  NOT NULL DEFAULT '',
				ADD COLUMN assembled_at DATETIME(6)  NULL`,
			`ALTER TABLE wms_event_records ADD INDEX idx_phase (entity_type, phase)`,
		},
	},
	{
		// interval-cost-columns: columns to hold conserved per-interval cost and to
		// attribute each usage row to its covering interval. Columns ONLY — the
		// assembly (intervalAt resolution + the SUM-back UPDATE) lives in the async
		// rollup (cmd/rollup), which shares the usage_attribution pass it already
		// builds. Additive and reversible (drop the columns).
		//   wms_event_records.cost_usd/cost_tokens  NULL = not yet assembled.
		//   usage_attribution.interval_id  a NON-key column (DEFAULT 0 = "no covering
		//     interval / not yet interval-attributed"), so the PK
		//     (message_id, entity_type, entity_id) and the SUM(weight)=1 invariant
		//     are untouched.
		Version: 20,
		Name:    "interval-cost-columns",
		Stmts: []string{
			`ALTER TABLE wms_event_records
				ADD COLUMN cost_usd    DECIMAL(14,6)   NULL,
				ADD COLUMN cost_tokens BIGINT UNSIGNED NULL`,
			`ALTER TABLE usage_attribution
				ADD COLUMN interval_id BIGINT UNSIGNED NOT NULL DEFAULT 0`,
			`ALTER TABLE usage_attribution ADD INDEX idx_ua_interval (interval_id)`,
		},
	},
	{
		// wms-intervals-create (B3 Wave 1): the unified interval table that will
		// subsume wms_event_records (kind='state') and agent_focus_intervals
		// (kind='focus') — B3-design §1.2. ADDITIVE ONLY: a new table beside the
		// old two. No dual-write, no backfill, no reader change, no rename — those
		// are Waves 2/3/4 (v23 backfill Func, v25 rename). Nothing reads or writes
		// this table yet, so it is reversible by DROP.
		//
		// The intrinsic columns mirror wms_event_records (v9 + v19 phase + v20 cost)
		// plus the focus-side columns (session_id/agent_name/started_at/ended_at)
		// and the new identity_source provenance column (§2). `kind` is the LOCKED
		// provenance discriminator; adding it to uq_open lets one entity hold a
		// concurrent open 'state' and open 'focus' row without colliding.
		//
		// uq_open is a CLOSED-interval uniqueness guard, NOT a single-open enforcer:
		// NULL ended_at is DISTINCT in a MySQL/MariaDB UNIQUE index, so it does not
		// cap open rows (same property wms_event_records.uq_open has today). The
		// single-open invariant stays procedural in the FOR-UPDATE writers (B3 §1.2
		// / red-team MF-4) — those carry over unchanged in later waves.
		//
		// Cross-engine: every type/clause is portable across MySQL 8.0 and
		// MariaDB 11.8 — DATETIME(6), DECIMAL(14,6),
		// BIGINT UNSIGNED, VARCHAR, ENGINE=InnoDB, named indexes; no MariaDB-only
		// syntax. CREATE TABLE IF NOT EXISTS runs verbatim through execMigrationStmt
		// (not an ADD-COLUMN ALTER), so a re-run is a no-op.
		Version: 21,
		Name:    "wms-intervals-create",
		Stmts: []string{
			`CREATE TABLE IF NOT EXISTS wms_intervals (
				id            BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
				kind          VARCHAR(16)  NOT NULL,
				entity_type   VARCHAR(32)  NOT NULL,
				entity_id     VARCHAR(128) NOT NULL,
				state         VARCHAR(32)  NOT NULL DEFAULT '',
				session_id    VARCHAR(64)  NOT NULL DEFAULT '',
				agent_name    VARCHAR(64)  NOT NULL DEFAULT '',
				host          VARCHAR(128) NOT NULL DEFAULT '',
				started_at    DATETIME(6)  NOT NULL,
				ended_at      DATETIME(6)  NULL,
				duration_ms   BIGINT       NULL,
				phase         VARCHAR(32)  NULL,
				phase_source  VARCHAR(16)  NOT NULL DEFAULT '',
				assembled_at  DATETIME(6)  NULL,
				cost_usd      DECIMAL(14,6) NULL,
				cost_tokens   BIGINT UNSIGNED NULL,
				identity_source VARCHAR(16) NOT NULL DEFAULT '',
				PRIMARY KEY (id),
				UNIQUE INDEX uq_open (entity_type, entity_id, kind, ended_at),
				INDEX idx_entity_time   (entity_type, entity_id, started_at),
				INDEX idx_started_ended (started_at, ended_at),
				INDEX idx_ended_started (ended_at, started_at),
				INDEX idx_duration      (duration_ms),
				INDEX idx_phase         (entity_type, phase),
				INDEX idx_assemble      (ended_at, assembled_at),
				INDEX idx_focus_lookup  (session_id, agent_name, started_at),
				INDEX idx_focus_open    (session_id, agent_name, ended_at),
				INDEX idx_kind_entity   (kind, entity_type, entity_id, started_at)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		},
	},
	{
		// wms-intervals-backfill (B3 Wave 2): copy the existing wms_event_records
		// and agent_focus_intervals rows into wms_intervals, then carry identity
		// onto the state rows from their contemporaneous focus intervals. Go Func
		// (peer of backfillV1ToV3) — runs under the migrate advisory lock.
		//
		// OD-2 R2 (operator-ruled FINAL, atomic, no post-deploy step): BOTH kinds
		// take FRESH auto-increment ids — NOT id-preservation. After the copy, one
		// in-migration UPDATE remaps usage_attribution.interval_id (v20) from the old
		// wms_event_records.id to the new wms_intervals.id, while wms_event_records
		// still exists (before the v25 rename). R1 (preserve the state id) was
		// REJECTED: the W2 dual-write claims wms_intervals ids 1..N at runtime BEFORE
		// this backfill runs, so an explicit-id INSERT would 1062-collide on the live
		// upgrade path — cleanroom-invisible. See §3.1 of the B3 design.
		//
		// Idempotent: NOT EXISTS guards on both INSERTs and the carry's
		// session_id=''/identity_source<>'direct' guard make a re-run insert/update
		// nothing. The W2 dual-write keeps wms_intervals current for NEW writes;
		// this Func is the one-shot history copy.
		Version: 23,
		Name:    "wms-intervals-backfill",
		Func:    backfillWmsIntervals,
	},
	{
		// wms-intervals-archive (B3 Wave 4): the unify is complete — every reader
		// and writer now targets wms_intervals (W3 cutover, dual-write dropped), and
		// the post-cutover phase/cost assembly is verified. Archive the two now-dead
		// source tables under archived_v2_* by RENAME — NEVER DROP — exactly as v17
		// archived the v1 base tables (the precedent above). RENAME is reversible at
		// the DB level (RENAME TABLE archived_v2_event_records TO wms_event_records,
		// etc.) so a regression can fully restore the pre-B3 layout.
		//
		// Safe to run because usage_attribution.interval_id was already remapped in
		// v23 (OD-2 R2) from wms_event_records.id to wms_intervals.id, so NO live
		// cost pointer survives into the archived table — nothing reads these names
		// after W3.
		//
		// Version 25 (not 24): v22/v24 are the dual-write and read-cutover CODE waves
		// — they ship in the binary, not as schema versions, so the migrations slice
		// gaps over them (OD-4). RENAME TABLE is portable across MySQL 8.0 and
		// MariaDB 11.8; it is not an ADD-COLUMN ALTER, so it runs verbatim
		// through execMigrationStmt. The runMigrations schema_version gate makes it
		// run exactly once — a re-run skips the applied version (RENAME is not itself
		// idempotent; the version gate is what makes the step safe to re-encounter,
		// same as v17).
		Version: 25,
		Name:    "wms-intervals-archive",
		Stmts: []string{
			`RENAME TABLE wms_event_records    TO archived_v2_event_records`,
			`RENAME TABLE agent_focus_intervals TO archived_v2_focus_intervals`,
		},
	},
	{
		Version: 26,
		Name:    "context-tag-seeds",
		Stmts: []string{
			`INSERT IGNORE INTO tags (tag_key, tag_value, is_seed, category, cardinality, description) VALUES
            ('product', '', 1, 'context', 'single', 'The ongoing product or area of work (e.g. teamster, homelab). Durable — rarely changes.'),
            ('feature', '', 1, 'context', 'single', 'The specific feature being built within a product. A short slug (e.g. dashboard-rework, add-tagging). Mutually exclusive with bug.'),
            ('bug', '', 1, 'context', 'single', 'The specific bug being fixed within a product. A short slug (e.g. migration-race, pie-chart-broken). Mutually exclusive with feature.')`,
		},
	},
	{
		// project-to-product: rename the legacy `project` tag_key to `product`,
		// preserving all entity_tags bindings (they reference tags.id, not key names).
		//
		// The `uq_tag (tag_key, tag_value)` unique index prevents a plain UPDATE when
		// a `product` stub already exists for the same tag_value. The Func handles
		// this by looping project rows: if no product row with the same value exists,
		// UPDATE the tag_key in place; if a product stub exists (the empty-value stub
		// from v26), entity_tags already points at the product row so we just DELETE
		// the project duplicate.
		//
		// Stmts run first: add component/product-version stubs and fix lifecycle
		// cardinality. Func runs after: perform the project→product merge.
		Version: 27,
		Name:    "project-to-product",
		Stmts: []string{
			`INSERT IGNORE INTO tags (tag_key, tag_value, is_seed, category, cardinality, description) VALUES
            ('component', '', 1, 'context', 'single', 'Subsystem within a product (e.g. networking, harness, ui). Secondary grouping below product.'),
            ('product-version', '', 1, 'context', 'single', 'Version or milestone being targeted (semver or milestone slug). Create-on-apply.')`,
			`UPDATE tags SET cardinality = 'single'
            WHERE tag_key IN ('phase', 'resolution', 'lifecycle')
              AND cardinality != 'single'`,
		},
		Func: mergeProjectToProduct,
	},
	{
		Version: 28,
		Name:    "tag-value-retired",
		Stmts: []string{
			`ALTER TABLE tags ADD COLUMN retired TINYINT(1) NOT NULL DEFAULT 0`,
		},
	},
	{
		Version: 29,
		Name:    "cost-views",
		Stmts: []string{
			// cost_facts: message-grained weighted cost. Conservation-exact vs
			// token_ledger: the LEFT JOIN means unattributed messages appear as
			// unallocated rows with entity '' and weight 1, so SUM(cost_usd) over
			// cost_facts equals SUM(cost_usd) over token_ledger. CREATE OR REPLACE
			// VIEW is idempotent — safe to re-run over a production DB that already
			// has this view (as created and validated live on the hub).
			`CREATE OR REPLACE VIEW cost_facts AS
SELECT
  tl.message_id, tl.session_id, tl.agent_name, tl.host, tl.model, tl.timestamp,
  COALESCE(ua.entity_type, '') AS entity_type,
  COALESCE(ua.entity_id, '')   AS entity_id,
  COALESCE(ua.weight, 1)       AS weight,
  tl.cost_usd * COALESCE(ua.weight, 1) AS cost_usd,
  CAST((tl.input_tokens + tl.output_tokens + tl.cache_read_tokens + tl.cache_write_tokens) * COALESCE(ua.weight, 1) AS UNSIGNED) AS tokens
FROM token_ledger tl
LEFT JOIN usage_attribution ua ON ua.message_id = tl.message_id`,
			// entity_tags_resolved: direct tags union workunit inheriting parent
			// outcome's tags. Per-key override: if a workunit has its own value for
			// a tag_key, the inherited outcome row for that key is suppressed — only
			// the workunit's own binding is visible. This preserves specificity while
			// ensuring a workunit without an explicit value falls back to the outcome.
			`CREATE OR REPLACE VIEW entity_tags_resolved AS
SELECT et.entity_type, et.entity_id, et.tag_id
FROM entity_tags et
UNION ALL
SELECT 'workunit', w.id, et.tag_id
FROM workunits w
JOIN entity_tags et ON et.entity_type = 'outcome' AND et.entity_id = w.outcome_id
JOIN tags ti ON ti.id = et.tag_id
WHERE NOT EXISTS (
  SELECT 1 FROM entity_tags e2 JOIN tags t2 ON t2.id = e2.tag_id
  WHERE e2.entity_type = 'workunit' AND e2.entity_id = w.id AND t2.tag_key = ti.tag_key
)`,
		},
	},
	{
		// required flag: a per-key property (like cardinality). When ANY row for a
		// tag_key has required=1, that key must be present on every workunit
		// (outcomes are exempt — they carry inherited context tags, not lifecycle
		// tags). work-type ships required by default — the primary work
		// classification. The ADD COLUMN is made idempotent by execMigrationStmt's
		// information_schema guard (cross-engine: MySQL 8.0 and MariaDB 11.8).
		Version: 30,
		Name:    "tag-required",
		Stmts: []string{
			`ALTER TABLE tags ADD COLUMN required TINYINT(1) NOT NULL DEFAULT 0 AFTER retired`,
			`UPDATE tags SET required = 1 WHERE tag_key = 'work-type'`,
		},
	},
	{
		// Widen tags.description 255→1024. The tag steward's purpose is rich,
		// rule-bearing classification descriptions ("the description IS the rule"),
		// but varchar(255) silently rejected the first live wms_describeTag calls
		// with Error 1406 (em-dashes are multibyte, eating the budget invisibly).
		// MODIFY COLUMN is supported on MySQL 8.0 and MariaDB 11.8 and is idempotent
		// (MODIFY to the same type is a no-op re-run on both engines). NOTE: this is
		// NOT an ADD COLUMN, so parseAddColumnAlter's information_schema guard does
		// not apply — re-run safety rests on MODIFY-to-same-type being a no-op.
		// Must precede v32's refined descriptions so the longer text fits.
		Version: 31,
		Name:    "tag-description-widen",
		Stmts: []string{
			`ALTER TABLE tags MODIFY description VARCHAR(1024) NOT NULL DEFAULT ''`,
		},
	},
	{
		// Capture the work-type rubric the live tag steward sharpened on the hub
		// into the shipped vocabulary, so fresh installs
		// get the refined, rule-bearing descriptions instead of the generic seeds.
		// Six of seven values are refined here (research/docs/infra/feature/bug from
		// this backfill, plus test from an earlier live refinement that had diverged
		// from the seed); refactor is left unchanged (already matches its seed).
		// Each UPDATE is idempotent (re-running writes the same text). Ordered after
		// v31 so the >255-char text fits. The original seeds (v12/v15) run first on a
		// fresh install, then this overwrites the six with the refined rubric.
		Version: 32,
		Name:    "worktype-rubric-refine",
		Stmts: []string{
			`UPDATE tags SET description = 'Investigation, audit, or synthesis whose output is knowledge (a finding or recommendation), not code or docs. Title starts Investigate/Recon/Audit/Explore/Evaluate/Inspect/Synthesize/Diagnose. Synthesis is research even under a docs/build outcome.' WHERE tag_key = 'work-type' AND tag_value = 'research'`,
			`UPDATE tags SET description = 'Authoring or rewriting documentation as the deliverable: README, architecture doc, spec, guide, comments. Output is the prose itself; title names a doc file or says write/rewrite/document. NOT investigation that feeds a doc (that is research).' WHERE tag_key = 'work-type' AND tag_value = 'docs'`,
			`UPDATE tags SET description = 'Infrastructure, build, deploy, CI, provisioning, host setup, or schema/migration plumbing: tooling/substrate, not user-facing behavior. Title: host setup, install/CI/systemd, DB schema scaffolding, exporter wiring. NOT a product capability users invoke.' WHERE tag_key = 'work-type' AND tag_value = 'infra'`,
			`UPDATE tags SET description = 'Adds a new capability that did not exist before: a new endpoint, panel, column, command, or integration. Title starts Add/Implement/Build/Create/Support and the result is new. NOT fixing broken behavior (bug), NOT restructuring code (refactor).' WHERE tag_key = 'work-type' AND tag_value = 'feature'`,
			`UPDATE tags SET description = 'Fixes incorrect existing behavior, a defect in something that already exists. Title starts Fix/Repair/Correct/Resolve, or restores a broken panel/metric/label. NOT adding something new (feature), NOT tooling/infra changes (infra).' WHERE tag_key = 'work-type' AND tag_value = 'bug'`,
			`UPDATE tags SET description = 'Validation run: exercising a deployed system end-to-end to confirm it behaves correctly. Apply when the primary output is a pass/fail verdict on deployed behavior, not new code.' WHERE tag_key = 'work-type' AND tag_value = 'test'`,
		},
	},
	{
		// Widen usage_attribution.method 32→48. The focus-attribution recovery
		// work adds two new method labels that exceed VARCHAR(32):
		// 'temporal_join_lead_session_fallback' (35 chars, the P1a lead-session
		// fallback) overflows with Error 1406, and 'transcript_focus_recovery'
		// (25) fits today but leaves no headroom. 48 comfortably holds both plus
		// future labels. MODIFY COLUMN to a wider VARCHAR is supported and
		// idempotent on MySQL 8.0 and MariaDB 11.8 (MODIFY to the same width is a
		// no-op re-run); it is NOT an ADD COLUMN, so parseAddColumnAlter's
		// information_schema guard does not apply — re-run safety rests on
		// MODIFY-to-same-type being a no-op, exactly as v31 did for tags.description.
		Version: 33,
		Name:    "widen-attribution-method",
		Stmts: []string{
			`ALTER TABLE usage_attribution MODIFY method VARCHAR(48) NOT NULL`,
		},
	},
	{
		// Add a `username` column to token_ledger and sessions so the
		// focus-attribution recovery pass can route a session to the correct
		// host-local ~/.claude transcript home: recovery is host+user-local, and
		// `host` alone does not disambiguate two users on one host. Both tables
		// already carry `host VARCHAR(128)` (the hostname, from TEAMSTER_HOST /
		// os.Hostname); only the user is missing — hence username only, no second
		// hostname column. The scraper/server stamping populates it; '' default
		// keeps every existing row and any unstamped writer valid.
		//
		// Each ADD COLUMN is its own single-clause ALTER so execMigrationStmt's
		// parseAddColumnAlter recognises it and skips the clause when the column
		// already exists (information_schema guard, identical on MySQL 8.0 and
		// MariaDB 11.8). That makes a re-run a no-op and prevents the 1060
		// duplicate-column race when several migrate() callers run on a fresh DB,
		// under the advisory lock the migrate loop already holds. No index:
		// recovery filters by host first, then locates the user home.
		Version: 34,
		Name:    "host-user-capture",
		Stmts: []string{
			`ALTER TABLE token_ledger ADD COLUMN username VARCHAR(64) NOT NULL DEFAULT '' AFTER host`,
			`ALTER TABLE sessions ADD COLUMN username VARCHAR(64) NOT NULL DEFAULT '' AFTER host`,
		},
	},
	{
		// recovery_evidence: the audit side table for the focus-attribution
		// recovery pass (--recover-focus). One row per recovered message records
		// the matched setFocus that justified the re-attribution — the entity and
		// the setFocus instant read from the transcript — so the operator can ask
		// "why is this $0.16 on outcome X" and get "wms_setFocus(X) at <ts>, before
		// this message" (spec §5.4). usage_attribution alone holds the resolved
		// entity but not the matched setFocus timestamp (and interval_id can't carry
		// a transcript instant), hence a side table. Keyed by message_id (1:1 with
		// the recovered usage_attribution row). Unrecover deletes these alongside
		// the recovery rows. CREATE TABLE IF NOT EXISTS is idempotent, so a re-run
		// under the migrate advisory lock is a clean no-op.
		Version: 35,
		Name:    "recovery-evidence",
		Stmts: []string{
			`CREATE TABLE IF NOT EXISTS recovery_evidence (
				message_id   VARCHAR(128) NOT NULL,
				entity_type  VARCHAR(32)  NOT NULL DEFAULT '',
				entity_id    VARCHAR(128) NOT NULL DEFAULT '',
				setfocus_at  DATETIME(6)  NOT NULL,
				recovered_at DATETIME(6)  NOT NULL,
				PRIMARY KEY (message_id),
				INDEX idx_re_entity (entity_type, entity_id)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		},
	},
	{
		// Seed the `user` tag key as context/single so the wms-mcp auto-applies
		// user:<creator> on every entity at creation (wu-user-identity Part B).
		// The key must exist with category='context', cardinality='single' on a
		// FRESH DB — without this seed it would be create-on-apply at the multi
		// default, the wrong cardinality. INSERT IGNORE on the uq_tag(tag_key,
		// tag_value) unique key makes the empty-value stub idempotent, exactly as
		// v26/v28 seed product/feature/bug/component. Matches the operator's live
		// runtime wms_defineTag so fresh installs and the :13306 test DB converge.
		Version: 36,
		Name:    "seed-user-tag-key",
		Stmts: []string{
			`INSERT IGNORE INTO tags (tag_key, tag_value, is_seed, category, cardinality, description) VALUES
				('user', '', 1, 'context', 'single', 'OS user that created the WMS entity; auto-applied at creation from the session/process user (TEAMSTER_USER else os user). Faceting key for multi-user fabrics.')`,
		},
	},
	{
		Version: 37,
		Name:    "warmup-recovery",
		Stmts: []string{
			`INSERT IGNORE INTO tags (tag_key, tag_value, is_seed, category, cardinality, description) VALUES
				('phase', 'admin', 1, 'lifecycle', 'single', 'Orientation/warmup/coordination cost before the session declared a work focus.')`,
			`CREATE TABLE IF NOT EXISTS warmup_evidence (
				message_id       VARCHAR(128) NOT NULL,
				entity_type      VARCHAR(32)  NOT NULL DEFAULT '',
				entity_id        VARCHAR(128) NOT NULL DEFAULT '',
				warmup_start     DATETIME(6)  NOT NULL,
				first_focus_at   DATETIME(6)  NOT NULL,
				recovered_at     DATETIME(6)  NOT NULL,
				PRIMARY KEY (message_id),
				INDEX idx_we_entity (entity_type, entity_id)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		},
	},
	{
		Version: 38,
		Name:    "synthesis-evidence",
		Stmts: []string{
			`CREATE TABLE IF NOT EXISTS synthesis_evidence (
				message_id       VARCHAR(128) NOT NULL,
				entity_type      VARCHAR(32)  NOT NULL DEFAULT '',
				entity_id        VARCHAR(128) NOT NULL DEFAULT '',
				session_id       VARCHAR(64)  NOT NULL DEFAULT '',
				confidence       VARCHAR(16)  NOT NULL DEFAULT '',
				evidence_excerpt TEXT         NOT NULL,
				mapping_source   VARCHAR(255) NOT NULL DEFAULT '',
				recovered_at     DATETIME(6)  NOT NULL,
				PRIMARY KEY (message_id),
				INDEX idx_se_entity (entity_type, entity_id),
				INDEX idx_se_session (session_id)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
			`INSERT IGNORE INTO tags (tag_key, tag_value, is_seed, category, cardinality, description) VALUES
				('source', '', 1, 'context', 'single', 'Provenance marker for WMS entities created by automated processes (e.g. source:synthesized for LLM-synthesized outcomes).')`,
		},
	},
	{
		Version: 39,
		Name:    "gap-recovery",
		Stmts: []string{
			`CREATE TABLE IF NOT EXISTS gap_evidence (
				message_id        VARCHAR(128) NOT NULL,
				entity_type       VARCHAR(32)  NOT NULL DEFAULT '',
				entity_id         VARCHAR(128) NOT NULL DEFAULT '',
				session_id        VARCHAR(64)  NOT NULL DEFAULT '',
				agent_name        VARCHAR(64)  NOT NULL DEFAULT '',
				resolution_method VARCHAR(48)  NOT NULL DEFAULT '',
				resolved_from_entity VARCHAR(192) NOT NULL DEFAULT '',
				recovered_at      DATETIME(6)  NOT NULL,
				PRIMARY KEY (message_id),
				INDEX idx_ge_entity (entity_type, entity_id),
				INDEX idx_ge_session (session_id)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		},
	},
	{
		// Mark phase and product as required (system-expected tags). The
		// sweep, classifier, and cost-by-product/phase dashboards depend on these.
		// work-type was already required since v30. Users can retire these via
		// wms_retireTag if they accept the dashboard/recovery consequences.
		Version: 40,
		Name:    "required-phase-product",
		Stmts: []string{
			`UPDATE tags SET required = 1 WHERE tag_key = 'phase'`,
			`UPDATE tags SET required = 1 WHERE tag_key = 'product'`,
		},
	},
	{
		// Extend entity_tags_resolved with lifecycle-tag promotion: when cost is
		// attributed to an outcome that has no lifecycle tag (work-type, phase),
		// bubble the dominant value from its workunits up to the outcome row.
		// This closes the "(untagged)" gap in cost explorer facets — lifecycle
		// tags live on workunits, but cost_facts can point at outcomes directly
		// (synthesized_outcome, gap_recovery, admin_warmup methods).
		//
		// The promotion picks the MODE (most-common value) per (outcome, tag_key)
		// via a correlated subquery with LIMIT 1. If no workunits carry the key,
		// no row is produced (LEFT JOIN semantics in the dashboard query handle
		// that as "(untagged)" — irreducible).
		//
		// Only lifecycle-category keys are promoted; context keys already inherit
		// downward (leg 2). The NOT EXISTS guard prevents promotion when the
		// outcome already carries an explicit binding for that key.
		Version: 41,
		Name:    "entity-tags-resolved-promote-lifecycle",
		Stmts: []string{
			`CREATE OR REPLACE VIEW entity_tags_resolved AS
/* Leg 1: direct tags */
SELECT et.entity_type, et.entity_id, et.tag_id
FROM entity_tags et
UNION ALL
/* Leg 2: inheritance DOWN — outcome CONTEXT tags → workunits (lifecycle excluded) */
SELECT 'workunit', w.id, et.tag_id
FROM workunits w
JOIN entity_tags et ON et.entity_type = 'outcome' AND et.entity_id = w.outcome_id
JOIN tags ti ON ti.id = et.tag_id AND ti.category = 'context'
WHERE NOT EXISTS (
  SELECT 1 FROM entity_tags e2 JOIN tags t2 ON t2.id = e2.tag_id
  WHERE e2.entity_type = 'workunit' AND e2.entity_id = w.id AND t2.tag_key = ti.tag_key
)
UNION ALL
/* Leg 3: promotion UP — workunit lifecycle tags → parent outcome (mode) */
SELECT 'outcome', o.id, dominant.tag_id
FROM outcomes o
JOIN (
  SELECT w2.outcome_id, et2.tag_id, t3.tag_key,
         ROW_NUMBER() OVER (PARTITION BY w2.outcome_id, t3.tag_key ORDER BY COUNT(*) DESC) AS rn
  FROM workunits w2
  JOIN entity_tags et2 ON et2.entity_type = 'workunit' AND et2.entity_id = w2.id
  JOIN tags t3 ON t3.id = et2.tag_id AND t3.category = 'lifecycle'
  GROUP BY w2.outcome_id, et2.tag_id, t3.tag_key
) dominant ON dominant.outcome_id = o.id AND dominant.rn = 1
WHERE NOT EXISTS (
  SELECT 1 FROM entity_tags e3 JOIN tags t4 ON t4.id = e3.tag_id
  WHERE e3.entity_type = 'outcome' AND e3.entity_id = o.id AND t4.tag_key = dominant.tag_key
)`,
		},
	},
	{
		Version: 42,
		Name:    "outcome-cost-rollup",
		Stmts: []string{
			`CREATE TABLE IF NOT EXISTS outcome_cost_rollup (
				bucket_day   DATE         NOT NULL,
				outcome_id   VARCHAR(64)  NOT NULL,
				source_type  VARCHAR(32)  NOT NULL,
				source_id    VARCHAR(128) NOT NULL DEFAULT '',
				model        VARCHAR(64)  NOT NULL DEFAULT '',
				agent_name   VARCHAR(128) NOT NULL DEFAULT '',
				tokens       BIGINT UNSIGNED NOT NULL DEFAULT 0,
				cost_usd     DECIMAL(12,6) NOT NULL DEFAULT 0,
				PRIMARY KEY (bucket_day, outcome_id, source_type, source_id, model, agent_name),
				INDEX idx_ocr_outcome (outcome_id),
				INDEX idx_ocr_day (bucket_day)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		},
	},
	{
		Version: 43,
		Name:    "cost-rollup-hourly-grain",
		Stmts: []string{
			`ALTER TABLE cost_rollup ADD COLUMN bucket_hour DATETIME NOT NULL DEFAULT '1970-01-01' AFTER bucket_day`,
			`UPDATE cost_rollup SET bucket_hour = bucket_day`,
			`ALTER TABLE cost_rollup DROP PRIMARY KEY, ADD PRIMARY KEY (bucket_hour, entity_type, entity_id, agent_name, model)`,
			`ALTER TABLE outcome_cost_rollup ADD COLUMN bucket_hour DATETIME NOT NULL DEFAULT '1970-01-01' AFTER bucket_day`,
			`UPDATE outcome_cost_rollup SET bucket_hour = bucket_day`,
			`ALTER TABLE outcome_cost_rollup DROP PRIMARY KEY, ADD PRIMARY KEY (bucket_hour, outcome_id, source_type, source_id, model, agent_name)`,
		},
	},
	{
		Version: 44,
		Name:    "tag-conventions",
		Stmts: []string{
			`ALTER TABLE tags ADD COLUMN scope VARCHAR(16) NOT NULL DEFAULT ''`,
			`ALTER TABLE tags ADD COLUMN exclusion_group VARCHAR(64) NOT NULL DEFAULT ''`,
			`ALTER TABLE tags ADD COLUMN auto_extract VARCHAR(32) NOT NULL DEFAULT ''`,
			`ALTER TABLE tags ADD COLUMN interview VARCHAR(16) NOT NULL DEFAULT 'propose'`,
			`UPDATE tags SET scope = 'outcome' WHERE tag_key IN ('product','priority','product-version','feature','bug')`,
			`UPDATE tags SET scope = 'workunit' WHERE tag_key IN ('component','phase','work-type','resolution')`,
			`UPDATE tags SET exclusion_group = 'work-scope' WHERE tag_key IN ('feature','bug')`,
			`UPDATE tags SET auto_extract = 'git' WHERE tag_key LIKE 'github.%' OR tag_key LIKE 'gitlab.%' OR tag_key LIKE 'git.%' OR tag_key LIKE 'jira.%' OR tag_key LIKE 'linear.%'`,
			`UPDATE tags SET interview = 'auto' WHERE tag_key LIKE 'github.%' OR tag_key LIKE 'gitlab.%' OR tag_key LIKE 'git.%'`,
			`UPDATE tags SET interview = 'skip' WHERE tag_key IN ('phase','work-type','resolution','lifecycle','component','user','source')`,
		},
	},
	{
		// Brief-directive recovery: attribute a focus-less remote TEAMMATE's cost
		// to the entity its dispatch brief told it to focus on (the mandated
		// wms_setFocus directive the teammate never executed). The remote scraper
		// ships the directive to /focus-timeline as a kind='focus' interval with
		// identity_source='brief_directive'; rollup --recover-directives resolves
		// it to an outcome and re-attributes the session's unallocated/skipped
		// messages with method='brief_directive_recovery'. Reversible via
		// --unrecover-directives. directive_evidence records the provenance.
		Version: 45,
		Name:    "brief-directive-recovery",
		Stmts: []string{
			`CREATE TABLE IF NOT EXISTS directive_evidence (
				message_id    VARCHAR(128) NOT NULL,
				entity_type   VARCHAR(32)  NOT NULL DEFAULT '',
				entity_id     VARCHAR(128) NOT NULL DEFAULT '',
				session_id    VARCHAR(64)  NOT NULL DEFAULT '',
				agent_name    VARCHAR(128) NOT NULL DEFAULT '',
				directive_type VARCHAR(32) NOT NULL DEFAULT '',
				directive_id  VARCHAR(128) NOT NULL DEFAULT '',
				recovered_at  DATETIME(6)  NOT NULL,
				PRIMARY KEY (message_id),
				INDEX idx_de_entity (entity_type, entity_id),
				INDEX idx_de_session (session_id)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		},
	},
	{
		// focus-interval-repair: provenance for the one-time repair of negative-width
		// focus intervals (ended_at < started_at) produced by the dual-writer / async
		// race before the focus-interval-dual-writer fix. rollup --repair-focus-intervals
		// recomputes each inverted row's ended_at from its successor in the
		// (session, agent) focus chain and records the prior (bad) ended_at here so the
		// repair is reversible via --unrepair-focus-intervals. interval_id is the PK of
		// the repaired wms_intervals row.
		Version: 46,
		Name:    "focus-interval-repair",
		Stmts: []string{
			`CREATE TABLE IF NOT EXISTS focus_interval_repair (
				interval_id     BIGINT UNSIGNED NOT NULL,
				prior_ended_at  DATETIME(6)  NULL,
				new_ended_at    DATETIME(6)  NULL,
				repaired_at     DATETIME(6)  NOT NULL,
				PRIMARY KEY (interval_id)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		},
	},
	{
		// lifecycle-category-backfill: repair tag value rows for system-managed
		// lifecycle keys (phase, work-type, resolution, lifecycle) that were
		// created with category='context' by the TagEntity / sweep_llm applyTag
		// code paths before the category-inheritance fix. Those code paths omitted
		// the category column in their INSERT, so new agent-created values (e.g.
		// phase:exec, phase:investigate) inherited the column DEFAULT 'context'
		// instead of the key's lifecycle category. The tag editor's loadKeyGroups
		// query sorts context-category rows first, so a single misclassified value
		// caused the entire key to appear in the context panel rather than the
		// lifecycle panel (L hotkey). This UPDATE is idempotent — safe on fresh
		// installs (no rows match) and heals any drifted instance.
		Version: 47,
		Name:    "lifecycle-category-backfill",
		Stmts: []string{
			`UPDATE tags SET category = 'lifecycle'
				WHERE tag_key IN ('phase', 'work-type', 'resolution', 'lifecycle')
				  AND category != 'lifecycle'`,
		},
	},
	{
		// Widen synthesis_evidence.confidence varchar(16)→varchar(32). The value
		// "temporal_correlation" (21 chars) written by synthesize_remote.go exceeds
		// the current limit, producing Error 1406 on every rollup sweep. MODIFY
		// COLUMN to a wider VARCHAR is supported and idempotent on MySQL 8.0 and
		// MariaDB 11.8 (re-run is a no-op), exactly as v31/v33 widened other columns.
		Version: 48,
		Name:    "widen-synthesis-confidence",
		Stmts: []string{
			`ALTER TABLE synthesis_evidence MODIFY confidence VARCHAR(32) NOT NULL DEFAULT ''`,
		},
	},
	{
		Version: 49,
		Name:    "add-facet-source",
		Stmts: []string{
			`ALTER TABLE tags ADD COLUMN facet_source VARCHAR(64) NOT NULL DEFAULT '' AFTER interview`,
			// Set facet_source on existing feature/bug rows.
			`UPDATE tags SET facet_source = 'work-type' WHERE tag_key IN ('feature', 'bug') AND facet_source = ''`,
			// Seed the 6 new facet keys with full metadata.
			// INSERT IGNORE so this is idempotent if the keys already exist from create-on-apply or DefineTag.
			`INSERT IGNORE INTO tags (tag_key, tag_value, is_seed, category, cardinality, description, scope, exclusion_group, interview, facet_source)
			 VALUES
			 ('refactor', '', 1, 'context', 'single', 'Refactor slug — identifies the specific refactoring purpose', 'outcome', 'work-scope', 'propose', 'work-type'),
			 ('infra', '', 1, 'context', 'single', 'Infrastructure slug — identifies the specific infra work', 'outcome', 'work-scope', 'propose', 'work-type'),
			 ('docs', '', 1, 'context', 'single', 'Documentation slug — identifies the specific doc effort', 'outcome', 'work-scope', 'propose', 'work-type'),
			 ('research', '', 1, 'context', 'single', 'Research slug — identifies the specific investigation', 'outcome', 'work-scope', 'propose', 'work-type'),
			 ('test', '', 1, 'context', 'single', 'Test slug — identifies the specific validation target', 'outcome', 'work-scope', 'propose', 'work-type'),
			 ('admin', '', 1, 'context', 'single', 'Admin slug — identifies the specific admin task', 'outcome', 'work-scope', 'propose', 'work-type')`,
			// For rows that already existed (from create-on-apply or DefineTag), set missing metadata.
			`UPDATE tags SET facet_source = 'work-type', scope = 'outcome', exclusion_group = 'work-scope', interview = 'propose', cardinality = 'single'
			 WHERE tag_key IN ('refactor', 'infra', 'docs', 'research', 'test', 'admin') AND facet_source = ''`,
			// Also ensure feature and bug have exclusion_group and scope (belt-and-suspenders with v44).
			`UPDATE tags SET exclusion_group = 'work-scope' WHERE tag_key IN ('feature', 'bug') AND exclusion_group = ''`,
		},
	},
	{
		// phase-assembled-at-decouple: split the classifier's phase-derivation
		// watermark off wms_intervals.assembled_at into its own column.
		//
		// assembled_at was overloaded by two subsystems: the rollup's
		// AssembleIntervalCost uses it as the COST watermark (clear-then-reassemble
		// idempotency, run every rollup pass), while the phase classifier used it as
		// its idempotency key (ListIntervalsNeedingPhase / MarkIntervalAssembled).
		// Every rollup pass NULLed assembled_at on all state intervals then
		// re-stamped only cost-bearing ones, destroying the classifier's watermark:
		// the classifier re-derived the oldest batch forever and never reached
		// recent intervals, so review/rework/build phase went unclassified.
		//
		// phase_assembled_at is now the classifier's private watermark; assembled_at
		// stays the cost watermark. The ADD COLUMN is made idempotent by
		// execMigrationStmt's information_schema guard. The backfill seeds the new
		// column from assembled_at for every interval that already has a derived
		// phase, so existing good classifications are preserved and only the
		// unclassified backlog is re-derived on the next forward pass.
		Version: 50,
		Name:    "phase-assembled-at-decouple",
		Stmts: []string{
			`ALTER TABLE wms_intervals ADD COLUMN phase_assembled_at DATETIME(6) NULL AFTER assembled_at`,
			`UPDATE wms_intervals SET phase_assembled_at = assembled_at WHERE phase IS NOT NULL AND phase != ''`,
		},
	},
	{
		// codex-support: Codex is a second runtime alongside Claude Code (WP3 of
		// Teamster Codex support). The codex-scraper tailer is the sole writer of
		// Codex sessions/token_ledger rows -- hookd's hook-event pipeline never
		// fires for Codex, so the tailer must upsert the sessions row itself from
		// session_meta + turn_context. runtime lets dashboards/queries segment
		// Claude vs Codex without a join; cwd/model/originator/cli_version carry
		// Codex-specific session context Claude's sessions row has never needed.
		// reasoning_output_tokens preserves Codex's distinct reasoning token count
		// for fidelity even though it prices at the output rate (folded into
		// output_tokens for pricing.ComputeCost, which has no separate bucket).
		Version: 51,
		Name:    "codex-support",
		Stmts: []string{
			`ALTER TABLE sessions
					ADD COLUMN runtime     VARCHAR(16)  NOT NULL DEFAULT 'claude_code' AFTER agent_name,
					ADD COLUMN cwd         VARCHAR(512) NOT NULL DEFAULT '' AFTER username,
					ADD COLUMN model       VARCHAR(128) NOT NULL DEFAULT '' AFTER cwd,
					ADD COLUMN originator  VARCHAR(32)  NOT NULL DEFAULT '' AFTER model,
					ADD COLUMN cli_version VARCHAR(32)  NOT NULL DEFAULT '' AFTER originator`,
			`ALTER TABLE token_ledger
					ADD COLUMN runtime                 VARCHAR(16)     NOT NULL DEFAULT 'claude_code' AFTER agent_name,
					ADD COLUMN reasoning_output_tokens  BIGINT UNSIGNED NOT NULL DEFAULT 0 AFTER output_tokens`,
		},
	},
	{
		// muster-sessions-columns: additive columns on sessions for the agent
		// roster system (P0 §1.2). All NOT NULL DEFAULT '' so existing rows stay
		// valid with no backfill. VARCHAR(16) for relationship (not ENUM) so new
		// values (lead, teammate, subagent, peer, service) need no schema migration.
		Version: 52,
		Name:    "muster-sessions-columns",
		Stmts: []string{
			`ALTER TABLE sessions
				ADD COLUMN parent_session_id VARCHAR(64)  NOT NULL DEFAULT '' AFTER originator,
				ADD COLUMN parent_agent_name VARCHAR(64)  NOT NULL DEFAULT '' AFTER parent_session_id,
				ADD COLUMN relationship      VARCHAR(16)  NOT NULL DEFAULT '' AFTER parent_agent_name,
				ADD COLUMN bus_team           VARCHAR(64)  NOT NULL DEFAULT '' AFTER relationship`,
		},
	},
	{
		// muster-agent-roster: the canonical identity table for registered agents
		// (P0 §2.1). PK is roster_id (server-generated UUID), not (session_id,
		// agent_name). session_id is nullable — NULL means "registered but not yet
		// bound" (spawn-time registration, peer hasn't self-registered yet).
		// The UNIQUE KEY on (session_id, agent_name) allows multiple NULLs in
		// session_id (MySQL 8.0 / MariaDB 11.8 behavior for UNIQUE indexes).
		Version: 53,
		Name:    "muster-agent-roster",
		Stmts: []string{
			`CREATE TABLE IF NOT EXISTS agent_roster (
				roster_id    VARCHAR(36)  NOT NULL,
				session_id   VARCHAR(64)  DEFAULT NULL,
				agent_name   VARCHAR(64)  NOT NULL DEFAULT '',
				host         VARCHAR(128) NOT NULL DEFAULT '',
				runtime      VARCHAR(16)  NOT NULL DEFAULT '',
				model        VARCHAR(128) NOT NULL DEFAULT '',
				relationship VARCHAR(16)  NOT NULL DEFAULT '',
				team_name    VARCHAR(64)  NOT NULL DEFAULT '',
				bus_team     VARCHAR(64)  NOT NULL DEFAULT '',
				parent_ref   VARCHAR(36)  DEFAULT NULL,
				created_at   DATETIME(6)  NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
				bound_at     DATETIME(6)  DEFAULT NULL,
				PRIMARY KEY (roster_id),
				UNIQUE KEY uq_roster_identity (session_id, agent_name),
				INDEX idx_roster_host (host),
				INDEX idx_roster_bus_team (bus_team),
				INDEX idx_roster_parent (parent_ref)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		},
	},
	{
		// muster-agent-tokens: bearer-token credentials for roster entries (P0
		// §2.1). token_hash is SHA-256 hex (64 chars); the raw token is NEVER
		// stored. FK to agent_roster is logical only — no physical FOREIGN KEY
		// constraint, matching the existing pattern (sessions uses no FKs to
		// other domain tables).
		Version: 54,
		Name:    "muster-agent-tokens",
		Stmts: []string{
			`CREATE TABLE IF NOT EXISTS agent_tokens (
				token_hash   VARCHAR(64)  NOT NULL,
				roster_id    VARCHAR(36)  NOT NULL,
				issued_at    DATETIME(6)  NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
				expires_at   DATETIME(6)  DEFAULT NULL,
				revoked_at   DATETIME(6)  DEFAULT NULL,
				last_used_at DATETIME(6)  DEFAULT NULL,
				PRIMARY KEY (token_hash),
				INDEX idx_tokens_roster (roster_id)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		},
	},
	{
		// agent-health-gauge: per-agent health snapshot table owned by the
		// agenthealth concern (P2). Logically separate from the roster/session
		// tables (BOUNDARIES.md R2) but in the same MySQL instance (composed
		// mode). PK is (host, session_id, agent_name) — the collector's natural
		// key, avoiding a roster_resolveId round trip on every write. roster_id
		// is a cached FK for cross-concern joins. Upsert (last-write-wins)
		// semantics, not append-only.
		Version: 55,
		Name:    "agent-health-gauge",
		Stmts: []string{
			`CREATE TABLE IF NOT EXISTS agent_health_gauge (
				host                    VARCHAR(128) NOT NULL,
				session_id              VARCHAR(64)  NOT NULL,
				agent_name              VARCHAR(64)  NOT NULL DEFAULT '',
				roster_id               VARCHAR(36)  DEFAULT NULL,
				runtime                 VARCHAR(16)  NOT NULL DEFAULT 'claude_code',
				model                   VARCHAR(128) NOT NULL DEFAULT '',
				long_context_active     TINYINT(1)   NOT NULL DEFAULT 0,
				context_window_tokens   BIGINT       NOT NULL DEFAULT 0,
				context_tokens_used     BIGINT       NOT NULL DEFAULT 0,
				context_tokens_free     BIGINT       NOT NULL DEFAULT 0,
				context_fill_pct        DOUBLE       NOT NULL DEFAULT 0,
				context_reset_suspected TINYINT(1)   NOT NULL DEFAULT 0,
				composition_json        LONGTEXT     DEFAULT NULL,
				tokens_in_total         BIGINT       NOT NULL DEFAULT 0,
				tokens_out_total        BIGINT       NOT NULL DEFAULT 0,
				tool_call_counts_json   LONGTEXT     DEFAULT NULL,
				last_activity_ts        DATETIME(6)  DEFAULT NULL,
				last_activity_tool      VARCHAR(128) NOT NULL DEFAULT '',
				last_activity_display   VARCHAR(512) NOT NULL DEFAULT '',
				pressure_level          VARCHAR(16)  NOT NULL DEFAULT 'ok',
				pressure_level_since    DATETIME(6)  DEFAULT NULL,
				collector_status        VARCHAR(16)  NOT NULL DEFAULT 'fresh',
				updated_at              DATETIME(6)  NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6),
				fidelity_notes          LONGTEXT     DEFAULT NULL,
				PRIMARY KEY (host, session_id, agent_name),
				KEY idx_gauge_roster (roster_id),
				KEY idx_gauge_updated (updated_at)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		},
	},
	{
		// context_source distinguishes an authoritative statusLine-reported
		// context window (POST /context, exact — Claude Code's own resolved
		// context_window_size, plan/entitlement-aware) from health-collector's
		// own model-name heuristic (the "[1m]" suffix table, which the
		// context-window-detection research confirmed is frequently wrong).
		// health-collector defers to a fresh 'statusline' row instead of
		// recomputing the heuristic over it.
		Version: 56,
		Name:    "gauge-context-source",
		Stmts: []string{
			`ALTER TABLE agent_health_gauge
				ADD COLUMN context_source VARCHAR(16) NOT NULL DEFAULT 'heuristic'`,
		},
	},
	{
		// session_cost_usd carries statusLine's cost.total_cost_usd (POST
		// /context), the same session-wide dollar figure Claude Code already
		// shows on-screen. Only ever set by a main-statusLine tick (the
		// lead's own agent_name="" row) — subagentStatusLine's per-task
		// payload has no per-task cost field, so teammate rows keep the
		// column at its default 0.
		Version: 57,
		Name:    "gauge-session-cost",
		Stmts: []string{
			`ALTER TABLE agent_health_gauge
				ADD COLUMN session_cost_usd DOUBLE NOT NULL DEFAULT 0`,
		},
	},
	{
		// tool_calls_total is a materialized scalar sum of the tool
		// counts already carried (unstructured) in tool_call_counts_json
		// -- health-collector now also sources it from Prometheus's
		// teamster_tool_calls_total counter, letting the health MCP list
		// view and ctop's T column read it without a JSON-parse per row.
		Version: 58,
		Name:    "gauge-tool-calls-total",
		Stmts: []string{
			`ALTER TABLE agent_health_gauge
				ADD COLUMN tool_calls_total BIGINT NOT NULL DEFAULT 0`,
		},
	},
	{
		// statusline_json holds statusLine fields that don't warrant their
		// own column (cache_read/creation_input_tokens, output_tokens from
		// the main statusLine; status from subagentStatusLine tasks) — a
		// pre-encoded JSON object string, rendered by dashboards when
		// present (same pattern as composition_json/tool_call_counts_json).
		Version: 59,
		Name:    "gauge-statusline-json",
		Stmts: []string{
			`ALTER TABLE agent_health_gauge
				ADD COLUMN statusline_json LONGTEXT DEFAULT NULL`,
		},
	},
	{
		Version: 60,
		Name:    "gauge-context-reported-at",
		Stmts: []string{
			`ALTER TABLE agent_health_gauge
				ADD COLUMN context_reported_at DATETIME(6) DEFAULT NULL`,
		},
	},
	{
		// session_total_cost_usd is the full session's spend — SUM(cost_usd)
		// across every agent_name in token_ledger for the session, including
		// agents already swept out of agent_health_gauge by SweepOffline's 2h
		// idle cutoff. Only ever set on the lead's row (agent_name=""), since
		// health-collector computes it once per session per tick rather than
		// once per teammate. Unlike session_cost_usd (per-agent, can only grow
		// while that agent is still polled), this is durable: token_ledger
		// rows are never deleted, so it never drops even after a teammate's
		// gauge row ages out.
		Version: 61,
		Name:    "gauge-session-total-cost",
		Stmts: []string{
			`ALTER TABLE agent_health_gauge
				ADD COLUMN session_total_cost_usd DOUBLE NOT NULL DEFAULT 0`,
		},
	},
	{
		// job_heartbeats stamps a job's last-completed-run time unconditionally,
		// independent of whatever else that run did or didn't write elsewhere.
		// First consumer: the "Classify Freshness" dashboard panel (bug4), which
		// previously measured time since the last phase_source='classifier'
		// write on wms_intervals and false-alarmed on the majority of passes
		// that legitimately have nothing to phase (the no-signal path only
		// stamps phase_source='').
		Version: 62,
		Name:    "job-heartbeats",
		Stmts: []string{
			`CREATE TABLE IF NOT EXISTS job_heartbeats (
				job_name    VARCHAR(64) NOT NULL,
				last_run_at DATETIME(6) NOT NULL,
				PRIMARY KEY (job_name)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		},
	},
	{
		// agent-id is CC's stable per-instance identifier (transcript filename
		// identity, present on every agent-typed hook event) — the universal
		// join key that lets hookd's registered numbered name (e.g. "@Explore-5")
		// be resolved by token-scraper and health-collector, which only know the
		// reusable type name. See agent-naming-v2 kit WP1/WP3c.
		Version: 63,
		Name:    "roster-agent-id",
		Stmts: []string{
			`ALTER TABLE agent_roster ADD COLUMN agent_id VARCHAR(64) NOT NULL DEFAULT ''`,
			`CREATE INDEX idx_roster_agent_id ON agent_roster (session_id, agent_id)`,
		},
	},
	{
		// worktype-cardinality-fix: v27 ("project-to-product") forced phase,
		// resolution, and lifecycle to single cardinality but omitted work-type,
		// leaving it at the multi default alongside the other three lifecycle
		// keys. TagEntity's single-cardinality guard reads cardinality off the
		// tags row, so work-type never got the replace-not-accumulate guard —
		// entities could (and did) accumulate multiple work-type values.
		// This only fixes the KEY's cardinality going forward; it does not
		// touch existing entity_tags rows, so already-double-tagged entities
		// are untouched by this migration (separate cleanup).
		Version: 64,
		Name:    "worktype-cardinality-fix",
		Stmts: []string{
			`UPDATE tags SET cardinality = 'single'
				WHERE tag_key = 'work-type' AND cardinality != 'single'`,
		},
	},
	{
		// outcome-true-cost-rollup (WP3 stage 1): a new derived fact table
		// answering "what did Outcome X really cost, including its child
		// outcomes" — built alongside outcome_cost_rollup but never modifying
		// it (see WP3-relations-reporting.md §5.1: 6 of 8 existing panels do
		// bare SUM()/COUNT() over outcome_cost_rollup and would silently
		// change meaning if a new source_type appeared there).
		//
		// relation_kind/miss_class/depth are populated by WP3 stage 2 (rework,
		// via outcome_relations); stage 1's build pass writes '' into both and
		// 0..N into depth for the child_outcome DAG legs only. Columns land
		// now so stage 2 is a query change with no further migration.
		//
		// DECIMAL(14,6) (not outcome_cost_rollup's (12,6)) — matches
		// cost_rollup's width; a deep closure's aggregated row can exceed
		// (12,6)'s $999,999.999999 cap. VARCHAR(128) for model/agent_name
		// (not outcome_cost_rollup's 64) — matches cost_rollup; narrowing
		// either is a silent truncating row-merge waiting to happen.
		//
		// 7-column PK mirrors outcome_cost_rollup's PK shape plus
		// relation_kind (kind must be in the key or a taxable and a
		// non-taxable edge between the same pair collide) — bucket_day and
		// miss_class are deliberately NOT in the PK, same as
		// outcome_cost_rollup's bucket_day.
		Version: 65,
		Name:    "outcome-true-cost-rollup",
		Stmts: []string{
			`CREATE TABLE IF NOT EXISTS outcome_true_cost_rollup (
				bucket_day    DATE         NOT NULL,
				bucket_hour   DATETIME     NOT NULL,
				outcome_id    VARCHAR(64)  NOT NULL,
				source_type   VARCHAR(32)  NOT NULL,
				source_id     VARCHAR(128) NOT NULL DEFAULT '',
				relation_kind VARCHAR(32)  NOT NULL DEFAULT '',
				miss_class    VARCHAR(16)  NOT NULL DEFAULT '',
				depth         SMALLINT     NOT NULL DEFAULT 0,
				model         VARCHAR(128) NOT NULL DEFAULT '',
				agent_name    VARCHAR(128) NOT NULL DEFAULT '',
				tokens        BIGINT UNSIGNED NOT NULL DEFAULT 0,
				cost_usd      DECIMAL(14,6)   NOT NULL DEFAULT 0,
				PRIMARY KEY (bucket_hour, outcome_id, source_type, source_id, relation_kind, model, agent_name),
				INDEX idx_tcr_outcome (outcome_id),
				INDEX idx_tcr_day (bucket_day),
				INDEX idx_tcr_kind (relation_kind)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		},
	},
	{
		// wp2-phase-worktype-weed: two independent vocabulary cleanups landing in
		// one migration, per WP2-phase-reconciliation.md and TAXONOMY.md.
		//
		// PART 1 (phase): the operator ruling is backfill, not grandfather (§3):
		// every historical phase='rework' row becomes 'iterate' in the SAME pass
		// that seeds the new value, so there is no dual-vocabulary window to design
		// around. warmup_recovery rows are excluded on principle (defense in depth
		// — they are hardcoded phase='admin' already, per recovery.go, so the
		// exclusion is currently a no-op but must stay explicit per the ruling: a
		// synthetic pre-focus accounting row must never silently pick up a real
		// phase value). Off-vocabulary phase tag values (agent free-typed, e.g.
		// phase:exec) are retired dynamically — NOT IN the legal set — rather
		// than a hardcoded list, so this migration retires whatever garbage exists
		// at run time, not just what was observed when this file was written.
		//
		// PART 2 (work-type): TAXONOMY.md §5/§6's ruled 18→11 vocabulary weed.
		// Kills 7 values (bugfix, build, design, review, rework, ops, security),
		// reclassifies their 16 live bindings to a safe default (antecedents are
		// not recoverable inside a migration — this is explicitly a coarse
		// first-pass reclassification, not an attempt to reconstruct history),
		// promotes 4 values to seeds (polish, investigation, admin, processor),
		// and bakes all 11 surviving descriptions from TAXONOMY.md §3.
		//
		// Audit trail: entity_tags' single-cardinality write is a bare
		// DELETE+INSERT with no snapshot (store.go), and this migration is pure
		// SQL — no Go-level file I/O is available to it the way
		// wms_snapshotEntityTags' JSONL snapshot works. wp2_migration_audit is the
		// durable, portable, pure-SQL answer: every (entity, old_value, new_value)
		// triple this migration rewrites is INSERTed here BEFORE the corresponding
		// UPDATE/DELETE runs, so the audit row exists before the mutation it
		// documents, never after. This table is permanent, not a scratch table —
		// it is the only record of what this migration changed on a hub with no
		// other snapshot mechanism for these entity_tags mutations.
		//
		// Reclassification collision safety: work-type's cardinality flag was
		// fixed to 'single' going forward by v64, but v64 explicitly did NOT touch
		// pre-existing entity_tags rows — an entity already double-tagged (e.g.
		// work-type:rework AND work-type:bug both bound, part of the D3 rider's 47
		// known double-tagged entities, NOT touched by this migration) would hit a
		// duplicate-PK error on a bare tag_id remap. Each of the three reclassify
		// targets therefore runs a delete-conflicting-row pass BEFORE the remap:
		// an entity that already carries the target value has its now-redundant
		// source binding deleted outright (the target binding already carries the
		// correct classification); every other entity gets its tag_id remapped in
		// place. phase's rename (rework→iterate) needs no such guard — 'iterate'
		// is a brand-new value with zero pre-existing bindings by construction, so
		// no entity can already hold both.
		//
		// D3 rider (cardinality=single + dedupe the 47 double-tagged entities) is
		// explicitly OUT of scope for this migration — needs its own operator
		// approval, per the kit.
		Version: 66,
		Name:    "wp2-phase-worktype-weed",
		Stmts: []string{
			// Durable audit trail for every entity_tags remap this migration performs.
			`CREATE TABLE IF NOT EXISTS wp2_migration_audit (
				id           BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
				entity_type  VARCHAR(32)  NOT NULL,
				entity_id    VARCHAR(128) NOT NULL,
				tag_key      VARCHAR(64)  NOT NULL,
				old_value    VARCHAR(128) NOT NULL,
				new_value    VARCHAR(128) NOT NULL,
				migrated_at  DATETIME(6)  NOT NULL,
				PRIMARY KEY (id),
				INDEX idx_wp2audit_entity (entity_type, entity_id)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,

			// --- PART 1: phase reconciliation + rename -------------------------

			// 1. Seed the new value. required=1: v40 (required-phase-product)
			// requires EVERY row of the phase key, not just the key overall —
			// ListTags/wms.Tag.Required reads the per-row column directly, no
			// key-level derivation in Go.
			`INSERT IGNORE INTO tags (tag_key, tag_value, is_seed, category, cardinality, required, description) VALUES
				('phase','iterate',1,'lifecycle','single',1,'Correction made BEFORE delivery — the build→test→iterate loop within a WorkUnit, re-entering an earlier phase to fix problems found before the work is accepted. NOT taxed: it is the cost of doing the work, not a penalty. Distinct from post-delivery rework, which is recorded as a typed relation edge to prior DELIVERED work, never as a phase value. Apply when an entity re-enters design/build/test after review sends it back, before acceptance.')`,

			// 2. Backfill: every historical rework interval becomes iterate. The
			// phase_source != 'warmup_recovery' guard is defense in depth (see
			// comment above the migration) — warmup rows are hardcoded 'admin' and
			// never 'rework', so this exclusion does not change today's row count,
			// only what happens if that ever stops being true.
			`UPDATE wms_intervals SET phase = 'iterate'
				WHERE phase = 'rework' AND phase_source != 'warmup_recovery'`,

			// 3. Audit, THEN remap: every entity_tags row currently pointing at
			// phase:rework's tag_id gets re-pointed at phase:iterate's tag_id.
			// 'iterate' has zero pre-existing bindings (it was just created above in
			// this same migration), so no entity can already hold both — a plain
			// remap is collision-free by construction, unlike the work-type
			// reclassifications in Part 2 below.
			`INSERT INTO wp2_migration_audit (entity_type, entity_id, tag_key, old_value, new_value, migrated_at)
				SELECT et.entity_type, et.entity_id, 'phase', 'rework', 'iterate', UTC_TIMESTAMP(6)
				FROM entity_tags et JOIN tags t ON t.id = et.tag_id
				WHERE t.tag_key = 'phase' AND t.tag_value = 'rework'`,
			`UPDATE entity_tags
				SET tag_id = (SELECT id FROM tags WHERE tag_key = 'phase' AND tag_value = 'iterate')
				WHERE tag_id = (SELECT id FROM tags WHERE tag_key = 'phase' AND tag_value = 'rework')`,

			// 4. Retire off-vocabulary phase tag values (phase:exec and any other
			// agent-typed value outside the legal set) — dynamic NOT IN, not a
			// hardcoded list, and excluding 'rework' here since it gets its own
			// explicit retirement in step 5 below, after the backfill/remap above
			// has run.
			`UPDATE tags SET retired = 1
				WHERE tag_key = 'phase'
				  AND tag_value NOT IN ('design','build','test','review','rework','iterate','admin')
				  AND retired = 0`,

			// 5. Retire the old seed row itself. Safe unconditionally at this point:
			// steps 2-3 have already moved every wms_intervals and entity_tags
			// reference off of it.
			`UPDATE tags SET retired = 1 WHERE tag_key = 'phase' AND tag_value = 'rework'`,

			// --- PART 2: work-type vocabulary weed (TAXONOMY.md § 18→11) -------

			// Ensure the 4 promoted values' rows exist before the reclassify step
			// below looks them up (mirrors v49's insert-if-missing-then-heal idiom
			// for facet keys) — INSERT IGNORE is a no-op for any of the four that
			// already exist as live create-on-apply rows.
			`INSERT IGNORE INTO tags (tag_key, tag_value, is_seed, category, cardinality, description) VALUES
				('work-type','polish',0,'lifecycle','single',''),
				('work-type','investigation',0,'lifecycle','single',''),
				('work-type','admin',0,'lifecycle','single',''),
				('work-type','processor',0,'lifecycle','single','')`,
			// required=1: v30 requires EVERY row of the work-type key, not just
			// the key overall (same reasoning as the phase:iterate seed above) —
			// heals both the freshly-inserted rows and any pre-existing
			// create-on-apply row that predates v30.
			`UPDATE tags SET is_seed = 1, category = 'lifecycle', cardinality = 'single', required = 1
				WHERE tag_key = 'work-type' AND tag_value IN ('polish','investigation','admin','processor')`,

			// Reclassify the 16 live bindings against the seven killed values.
			// Antecedents are not recoverable inside a migration, so every target is
			// a ruled safe default, not a reconstruction of history:
			//   rework (10)   -> bug           (default; a refactor split needs the
			//                                   antecedent this migration cannot see)
			//   review (5)    -> admin         (safe default for a reviewed
			//                                   deliverable's own work-type)
			//   security (1)  -> investigation (closed-ended: matches the live
			//                                   entity's shape per TAXONOMY.md §5)
			// Each target: audit every affected row, delete the source binding for
			// any entity that ALREADY carries the target value too (avoids a
			// duplicate-PK collision on the remap — see the migration-level comment
			// above), then remap every remaining source binding's tag_id in place.

			`INSERT INTO wp2_migration_audit (entity_type, entity_id, tag_key, old_value, new_value, migrated_at)
				SELECT et.entity_type, et.entity_id, 'work-type', 'rework', 'bug', UTC_TIMESTAMP(6)
				FROM entity_tags et JOIN tags t ON t.id = et.tag_id
				WHERE t.tag_key = 'work-type' AND t.tag_value = 'rework'`,
			`DELETE et FROM entity_tags et
				JOIN tags old_t ON old_t.id = et.tag_id AND old_t.tag_key = 'work-type' AND old_t.tag_value = 'rework'
				JOIN tags new_t ON new_t.tag_key = 'work-type' AND new_t.tag_value = 'bug'
				JOIN entity_tags et2 ON et2.entity_type = et.entity_type AND et2.entity_id = et.entity_id AND et2.tag_id = new_t.id`,
			`UPDATE entity_tags
				SET tag_id = (SELECT id FROM tags WHERE tag_key = 'work-type' AND tag_value = 'bug')
				WHERE tag_id = (SELECT id FROM tags WHERE tag_key = 'work-type' AND tag_value = 'rework')`,

			`INSERT INTO wp2_migration_audit (entity_type, entity_id, tag_key, old_value, new_value, migrated_at)
				SELECT et.entity_type, et.entity_id, 'work-type', 'review', 'admin', UTC_TIMESTAMP(6)
				FROM entity_tags et JOIN tags t ON t.id = et.tag_id
				WHERE t.tag_key = 'work-type' AND t.tag_value = 'review'`,
			`DELETE et FROM entity_tags et
				JOIN tags old_t ON old_t.id = et.tag_id AND old_t.tag_key = 'work-type' AND old_t.tag_value = 'review'
				JOIN tags new_t ON new_t.tag_key = 'work-type' AND new_t.tag_value = 'admin'
				JOIN entity_tags et2 ON et2.entity_type = et.entity_type AND et2.entity_id = et.entity_id AND et2.tag_id = new_t.id`,
			`UPDATE entity_tags
				SET tag_id = (SELECT id FROM tags WHERE tag_key = 'work-type' AND tag_value = 'admin')
				WHERE tag_id = (SELECT id FROM tags WHERE tag_key = 'work-type' AND tag_value = 'review')`,

			`INSERT INTO wp2_migration_audit (entity_type, entity_id, tag_key, old_value, new_value, migrated_at)
				SELECT et.entity_type, et.entity_id, 'work-type', 'security', 'investigation', UTC_TIMESTAMP(6)
				FROM entity_tags et JOIN tags t ON t.id = et.tag_id
				WHERE t.tag_key = 'work-type' AND t.tag_value = 'security'`,
			`DELETE et FROM entity_tags et
				JOIN tags old_t ON old_t.id = et.tag_id AND old_t.tag_key = 'work-type' AND old_t.tag_value = 'security'
				JOIN tags new_t ON new_t.tag_key = 'work-type' AND new_t.tag_value = 'investigation'
				JOIN entity_tags et2 ON et2.entity_type = et.entity_type AND et2.entity_id = et.entity_id AND et2.tag_id = new_t.id`,
			`UPDATE entity_tags
				SET tag_id = (SELECT id FROM tags WHERE tag_key = 'work-type' AND tag_value = 'investigation')
				WHERE tag_id = (SELECT id FROM tags WHERE tag_key = 'work-type' AND tag_value = 'security')`,

			// Retire the 7 killed values. Non-destructive (retired=1, never
			// deleted) — entity_tags rows referencing them (now none, after the
			// reclassification above) would survive regardless.
			`UPDATE tags SET retired = 1
				WHERE tag_key = 'work-type' AND tag_value IN ('bugfix','build','design','review','rework','ops','security')`,

			// Bake the eleven ruled descriptions (TAXONOMY.md §3) into every
			// surviving value, superseding whatever text each row carried before —
			// including the four already-seeded values whose old descriptions
			// predate the ruling (verbatim per the operator's own instruction for
			// polish; the other ten are TAXONOMY.md §3's definitions condensed to
			// this codebase's existing one-paragraph description style).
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

			// Add the polish slug key, mirroring v49's exact facet-key pattern.
			`INSERT IGNORE INTO tags (tag_key, tag_value, is_seed, category, cardinality, description, scope, exclusion_group, interview, facet_source)
				VALUES ('polish', '', 1, 'context', 'single', 'Polish slug — identifies the specific polish/experience-refinement effort', 'outcome', 'work-scope', 'propose', 'work-type')`,
			`UPDATE tags SET facet_source = 'work-type', scope = 'outcome', exclusion_group = 'work-scope', interview = 'propose', cardinality = 'single'
				WHERE tag_key = 'polish' AND facet_source = ''`,

			// Retire the rework slug key entirely (the key-metadata row plus every
			// value under it, e.g. rework:agent-naming) — non-destructive, per
			// TAXONOMY.md §6.2: typed relations (outcome_relations, WP3 stage 2)
			// are its replacement. Existing entity_tags bindings on these rows are
			// left untouched, same as any other retire.
			`UPDATE tags SET retired = 1 WHERE tag_key = 'rework'`,

			// Belt-and-suspenders: both phase and work-type are already-required
			// keys (v40/v30), so every row of either must carry required=1. Steps
			// 1 and the is_seed promotion above already set it on the exact 5 new
			// rows this migration adds; this catch-all also heals any row that
			// somehow drifted or was inserted through a path this migration
			// didn't anticipate, rather than depending solely on each earlier
			// statement having remembered the column.
			`UPDATE tags SET required = 1 WHERE tag_key IN ('phase', 'work-type') AND required != 1`,

			// Belt-and-suspenders, is_seed: v15's INSERT IGNORE seed for
			// work-type:test/docs (and the equivalent early seeds for
			// feature/bug/refactor/infra/research) is a no-op if the row
			// already existed — e.g. an entity was tagged work-type:test via
			// create-on-apply before v15 ever ran, leaving is_seed=0 on that
			// row FOREVER, since IGNORE only applies the VALUES on first
			// insert and no later migration re-asserts is_seed for it. Found
			// live: work-type:test carries is_seed=0 on the hub despite v15
			// intending 1. Rather than patch that one value, this closes the
			// whole class for every one of the 11 surviving work-type values
			// by name — idempotent and harmless for any that are already
			// correct, and closes the door on the same race recurring for any
			// of them without needing to first prove which ones are affected.
			`UPDATE tags SET is_seed = 1
				WHERE tag_key = 'work-type'
				  AND tag_value IN ('feature','bug','refactor','polish','docs','test','investigation','research','infra','admin','processor')
				  AND is_seed != 1`,
		},
	},
	{
		// relation-kinds (WP3 stage 2, first of two migrations — see
		// WP3-relations-reporting.md §3.2/§3.3 for the numbering rule: this
		// must be the LOWER of the pair, or a lower-numbered later step is
		// silently skipped by migrate()'s cur-version guard).
		//
		// Seeds the kind vocabulary as DATA, not a Go enum, so adding a kind
		// later is a migration rather than a query rewrite. taxable/miss_class
		// drive the true-cost rollup's rework leg (allocation.go); lineage
		// gates cycle-checking and transitive closure in relations.go — the
		// two circumstance-only kinds (discovered-during, duplicate-of) opt
		// out of both, since a chain of them carries no cost or derivation
		// meaning.
		Version: 67,
		Name:    "relation-kinds",
		Stmts: []string{
			`CREATE TABLE IF NOT EXISTS relation_kinds (
				kind        VARCHAR(32)  NOT NULL,
				taxable     TINYINT(1)   NOT NULL DEFAULT 0,
				miss_class  VARCHAR(16)  NOT NULL DEFAULT '',
				lineage     TINYINT(1)   NOT NULL DEFAULT 1,
				is_seed     TINYINT(1)   NOT NULL DEFAULT 1,
				description VARCHAR(255) NOT NULL DEFAULT '',
				PRIMARY KEY (kind)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
			`INSERT IGNORE INTO relation_kinds (kind, taxable, miss_class, lineage, description) VALUES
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
		// outcome-relations (WP3 stage 2, second of two — must be numbered
		// above relation-kinds; see that step's comment). A typed edge
		// between two work items: "from <kind> to", read as a sentence ("A
		// remediates B"). New table rather than a kind column on
		// entity_dependencies — three live readers (evaluateUnblock,
		// ListReadyWorkUnits, the DependencyCounts gauge) scan that table
		// with zero kind-filtering, so a rework edge landing there would
		// silently participate in blocker-cascade logic (§3.1).
		//
		// to_id is VARCHAR(191), wider than from_id's 64, because it doubles
		// as free text when to_type='external' — 191 is the utf8mb4
		// index-safe limit. kind is IN the unique key (not just a column) so
		// a taxable and a non-taxable edge between the same pair can
		// coexist. No FK constraints: the table is polymorphic across
		// from_type/to_type and admits external targets, so a single-column
		// FK is impossible — same reasoning as entity_dependencies.
		// Referential integrity is enforced in the writer (relations.go),
		// not the schema.
		Version: 68,
		Name:    "outcome-relations",
		Stmts: []string{
			`CREATE TABLE IF NOT EXISTS outcome_relations (
				id          BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
				kind        VARCHAR(32)  NOT NULL,
				from_type   VARCHAR(32)  NOT NULL,
				from_id     VARCHAR(64)  NOT NULL,
				to_type     VARCHAR(32)  NOT NULL,
				to_id       VARCHAR(191) NOT NULL,
				created_at  DATETIME(6)  NOT NULL,
				created_by  VARCHAR(64)  NOT NULL DEFAULT '',
				source      VARCHAR(16)  NOT NULL DEFAULT 'manual',
				note        VARCHAR(255) NOT NULL DEFAULT '',
				PRIMARY KEY (id),
				UNIQUE KEY uq_rel (kind, from_type, from_id, to_type, to_id),
				INDEX idx_rel_to   (kind, to_type, to_id),
				INDEX idx_rel_from (kind, from_type, from_id),
				INDEX idx_rel_created (created_at)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		},
	},
	{
		// dispatch-package (wu-schema-v69): adds per-workunit dispatch
		// metadata — brief (the full dispatch brief text; returned only by
		// GetWorkUnit/ClaimWorkUnit, never by ListWorkUnits/
		// ListReadyWorkUnits, so a list scan never pulls a potentially large
		// MEDIUMTEXT value) and claimed_at (stamped the moment an agent
		// claims or adopts the unit via ClaimWorkUnit's claim-state matrix)
		// — plus an append-only wms_deliverables table an agent writes its
		// closeout report to. Redelivery is allowed (a reopened/reclaimed
		// workunit can deliver again), so a consumer reading this table
		// takes the LAST row per entity, never assumes exactly one.
		Version: 69,
		Name:    "dispatch-package",
		Stmts: []string{
			`ALTER TABLE workunits
				ADD COLUMN brief MEDIUMTEXT NULL,
				ADD COLUMN claimed_at DATETIME(6) NULL`,
			`CREATE TABLE IF NOT EXISTS wms_deliverables (
				id             BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
				entity_type    VARCHAR(32)  NOT NULL,
				entity_id      VARCHAR(128) NOT NULL,
				agent_id       VARCHAR(128) NOT NULL,
				session_id     VARCHAR(128) NOT NULL,
				summary        TEXT         NOT NULL,
				result         MEDIUMTEXT   NOT NULL,
				artifact_paths TEXT,
				created_at     DATETIME(6)  NOT NULL,
				PRIMARY KEY (id)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
			`CREATE INDEX idx_deliverables_entity ON wms_deliverables(entity_type, entity_id)`,
		},
	},
	{
		// roster-lifecycle: agent_roster had no way to tell a dead session's
		// entry apart from a live one, so handleListAgents' roster-fallback
		// pass kept re-offering ghosts forever (any session that ever ran
		// under a team name permanently re-qualified via the team-name
		// match). updated_at is stamped explicitly by the store on every
		// Create/Upsert/Bind — the app layer sets it, not MySQL — mirroring
		// agent_health_gauge's own updated_at contract. DEFAULT/ON UPDATE
		// CURRENT_TIMESTAMP(6) exist only to backfill existing rows at ALTER
		// time and as a safety net; the Go code never relies on them.
		Version: 70,
		Name:    "roster-lifecycle",
		Stmts: []string{
			`ALTER TABLE agent_roster
				ADD COLUMN updated_at DATETIME(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6) ON UPDATE CURRENT_TIMESTAMP(6)`,
			`CREATE INDEX idx_roster_updated ON agent_roster (updated_at)`,
		},
	},
	{
		// on-hold-abandoned (WP9-state-model): two new statuses (`on_hold`,
		// `abandoned`) plus the sole reopen edge (`done`->`review`, R2). No
		// schema change — outcomes.status/workunits.status are unconstrained
		// VARCHAR(32) (Version 13), so the new string values need no
		// column-level migration, only this transition_rules seed. 28 rows:
		// 14 logical transitions x 2 entity types, mirroring the seed shape
		// at Version 13 above.
		//
		// Also retires resolution:abandoned's Version-13 description to
		// legacy wording (redteam finding, ruled): the tag value itself
		// stays — historical entities carry it and retiring would orphan
		// them — but post-R3 a new abandonment is recorded as status=
		// abandoned, not status=done plus this tag, so the seeded text must
		// stop describing it as the live mechanism. A plain UPDATE (not a
		// DELETE+re-INSERT) so it also heals any row a prior create-on-apply
		// left with drifted text. resolution:achieved's own description
		// never referenced "abandoned", so it needs no matching fix.
		Version: 71,
		Name:    "on-hold-abandoned",
		Stmts: []string{
			`UPDATE tags SET description = 'Legacy (pre-v0.3.0): abandonment was recorded as status=done plus this tag. New abandonments use status=abandoned; do not apply this value going forward.'
				WHERE tag_key = 'resolution' AND tag_value = 'abandoned'`,
			`INSERT IGNORE INTO transition_rules (entity_type, old_status, new_status, required_role) VALUES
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
		// WP3-DESIGN.md MINOR-1: the review sweep's wu-review-delivered rule
		// (a review-status WorkUnit with a wms_deliverables row, closed by
		// the sweep as `done`) tags a new resolution value with no prior
		// doc/seed home in the tree — TagEntity's create-on-apply behavior
		// means the value already works at runtime with zero rows here, so
		// this is a vocabulary-hygiene seed, not a correctness fix (kit §6b
		// Pattern 2: a mechanism introduced in one place, its cross-file
		// traces never updated). Same shape as Version 13's resolution seed
		// (category/cardinality per Version 14/27's later UPDATEs, applied
		// directly here since this seed lands after both).
		Version: 72,
		Name:    "resolution-swept-unreviewed",
		Stmts: []string{
			`INSERT IGNORE INTO tags (tag_key, tag_value, is_seed, category, cardinality, description) VALUES
				('resolution', 'swept-unreviewed', 1, 'lifecycle', 'single', 'WorkUnit closed by the nightly wms-review-sweep timer: a wms_deliverables row existed, so the sweep closed it done rather than abandoned, but no human reviewed the result. Deliberately silent on whether the delivered work was good — only that it exists and nobody looked.')`,
		},
	},
	{
		// model-pricing (pricing kit WP2): the externalized rate card. Rates
		// are DECIMAL(12,6) USD per MILLION tokens — exact and human-legible,
		// converted to per-token at read; never float. The WP3 temporal
		// columns (valid_from/valid_to) and the citation columns (source_url/
		// fetched_at, NOT NULL: rates are cited, never remembered) land in
		// this one migration so the table never needs a follow-up ALTER.
		// match_kind (exact|prefix|class) makes the resolution chain data
		// rather than code; variant (base|1m) is representable before any
		// context-window premium exists.
		//
		// model_key is utf8mb4_bin: the server default (utf8mb4_0900_ai_ci)
		// is case- and accent-insensitive, which would make the unique key
		// reject two keys the Go-side resolver (case-sensitive) treats as
		// distinct, and diverge from the SQLite backend.
		//
		// The unique key includes valid_from so a rate change is a new row at
		// a later valid_from; the same instant twice is a conflict. Seed rows
		// carry valid_from = the Unix epoch (store.SeedRateValidFrom) so all
		// existing history resolves against them, and are inserted by
		// seedModelPricing from the frozen store.ModelPricingSeedV1 table
		// (INSERT IGNORE: a re-run after a partial apply is a no-op).
		Version: 73,
		Name:    "model-pricing",
		Stmts: []string{
			`CREATE TABLE IF NOT EXISTS model_pricing (
				id                      BIGINT        NOT NULL AUTO_INCREMENT,
				runtime                 VARCHAR(32)   NOT NULL,
				match_kind              VARCHAR(16)   NOT NULL,
				model_key               VARCHAR(128)  CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
				variant                 VARCHAR(16)   NOT NULL DEFAULT 'base',
				input_per_mtok          DECIMAL(12,6) NOT NULL,
				output_per_mtok         DECIMAL(12,6) NOT NULL,
				cache_read_per_mtok     DECIMAL(12,6) NOT NULL,
				cache_write_5m_per_mtok DECIMAL(12,6) NOT NULL,
				cache_write_1h_per_mtok DECIMAL(12,6) NOT NULL,
				valid_from              DATETIME(6)   NOT NULL,
				valid_to                DATETIME(6)   NULL,
				source_url              VARCHAR(512)  NOT NULL,
				fetched_at              DATETIME(6)   NOT NULL,
				notes                   TEXT          NULL,
				PRIMARY KEY (id),
				UNIQUE KEY uq_model_pricing_key (runtime, match_kind, model_key, variant, valid_from),
				KEY idx_model_pricing_runtime (runtime, model_key)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		},
		Func: seedModelPricing,
	},
	{
		// cost-verification (pricing kit WP4A): the OTel reconciler's verdict
		// store. One row per (session_id, runtime), latest evaluation wins —
		// the dashboard question is "what is each session's status now", and
		// an append-per-pass history would grow by every live session on every
		// 10-minute rollup. The unique key is what makes the upsert possible.
		//
		// session_id is VARCHAR(64) to match token_ledger.session_id (the
		// column this row is verified against), not wider. details is
		// LONGTEXT holding a pre-encoded JSON object, the repo's pattern for
		// JSON payloads (see statusline_json): the JSON column type is an
		// alias for LONGTEXT on MariaDB but a distinct type on MySQL, which
		// would make this table's schema differ by engine.
		//
		// converged_at is NULL until the session was first observed converged
		// and is maintained by UpsertVerifications, not by a column default.
		Version: 74,
		Name:    "cost-verification",
		Stmts: []string{
			`CREATE TABLE IF NOT EXISTS cost_verification (
				id           BIGINT        NOT NULL AUTO_INCREMENT,
				session_id   VARCHAR(64)   NOT NULL,
				runtime      VARCHAR(32)   NOT NULL DEFAULT 'claude_code',
				hub_usd      DECIMAL(12,6) NOT NULL DEFAULT 0,
				vendor_usd   DECIMAL(12,6) NOT NULL DEFAULT 0,
				delta_usd    DECIMAL(12,6) NOT NULL DEFAULT 0,
				verdict      VARCHAR(32)   NOT NULL,
				converged_at DATETIME(6)   NULL,
				evaluated_at DATETIME(6)   NOT NULL,
				details      LONGTEXT      NULL,
				PRIMARY KEY (id),
				UNIQUE KEY uq_cv_session (session_id, runtime),
				KEY idx_cv_verdict (verdict),
				KEY idx_cv_evaluated (evaluated_at)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		},
	},
	{
		// rate_id records the model_pricing.id that priced each token_ledger row.
		// NULL means unstamped (pre-migration history). No FK: the relationship is
		// enforced in the application to avoid lock risk on a high-volume table.
		// reprice_journal is the audit trail for retroactive repricing.
		Version: 75,
		Name:    "token-ledger-rate-id",
		Stmts: []string{
			`ALTER TABLE token_ledger ADD COLUMN rate_id BIGINT NULL`,
			`ALTER TABLE token_ledger ADD INDEX idx_token_ledger_rate_id (rate_id)`,
			`CREATE TABLE IF NOT EXISTS reprice_journal (
				id           BIGINT        NOT NULL AUTO_INCREMENT,
				session_id   VARCHAR(64)   NOT NULL,
				message_id   VARCHAR(128)  NOT NULL,
				old_cost_usd DECIMAL(12,6) NOT NULL,
				new_cost_usd DECIMAL(12,6) NOT NULL,
				old_rate_id  BIGINT        NULL,
				new_rate_id  BIGINT        NULL,
				reason       VARCHAR(256)  NOT NULL,
				operator     VARCHAR(64)   NOT NULL,
				repriced_at  DATETIME(6)   NOT NULL,
				PRIMARY KEY (id),
				KEY idx_reprice_journal_session (session_id),
				KEY idx_reprice_journal_time (repriced_at)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
		},
	},
	{
		// embedded-fallback sentinel (pricing kit WP3): one reserved rate row per
		// runtime, stamped as rate_id on ledger rows priced from the embedded
		// tables, so they are distinguishable from NULL (pre-migration history).
		// Rates are zero and the reprice drift query excludes the rows. INSERT
		// IGNORE: a re-run is a no-op.
		Version: 76,
		Name:    "embedded-fallback-sentinel",
		Stmts:   []string{},
		Func:    seedEmbeddedFallbackSentinels,
	},
	{
		// description is the human-readable label for an anonymous
		// sub-subagent (Agent-tool tool_input.description / .meta.json sidecar).
		Version: 77,
		Name:    "roster-description",
		Stmts: []string{
			`ALTER TABLE agent_roster ADD COLUMN description VARCHAR(255) NOT NULL DEFAULT ''`,
		},
	},
	{
		// key_description is the KEY's own rubric ("what this dimension is for"),
		// distinct from description (per-value: "when to apply this value").
		// Denormalized onto every row of a key like category/cardinality/required.
		// Backfills are fill-if-empty so a re-run is a no-op.
		Version: 78,
		Name:    "tag-key-description",
		Stmts: []string{
			`ALTER TABLE tags ADD COLUMN key_description VARCHAR(1024) NOT NULL DEFAULT '' AFTER description`,
			`UPDATE tags t
			   JOIN (SELECT tag_key, MIN(description) AS d FROM tags
			         WHERE tag_value = '' AND description <> '' GROUP BY tag_key) s
			     ON s.tag_key = t.tag_key
			    SET t.key_description = s.d
			  WHERE t.key_description = ''`,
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
		// Blank harness auto team names ("session-" + exactly 8 lowercase hex)
		// in agent_roster.team_name and sessions.team_name, journalling every
		// value it blanks to team_name_cleanup_journal first.
		//
		// Context: these are the harness's implicit team (--team-name, forwarded
		// by the Python hook client as _team_name), which is never a team
		// registerPeer knows. They were written onto teammate roster rows at
		// registration; the observed #43 rows are teammate rows. The sessions leg
		// exists because a model that passes an auto name to registerPeer reached
		// UpsertSession / SetSessionTeam, a path that was live before the guard. The display was never wrong
		// - registeredTeamFor filtered them on read - so this cleans data, not
		// behaviour. The write side is closed by the store-level guard
		// (store.IsAutoTeamName).
		//
		// Purpose: on a hub whose auto-named rows have already aged out through
		// ordinary retention this is expected to blank nothing, so its value is
		// the restore path, not the initial cleanup. `teamster restore` loads
		// dumps at SQL level, bypassing the Go store guard: RestoreMySQL
		// (internal/backup/restore.go:144) -> restoreDatabase (:167, opened with
		// WithSkipMigrate) -> Store.Restore (internal/store/mysql/admin.go:82),
		// a mysql-client import. `teamster clone`'s data leg runs exactly that
		// command on the target (cmd/teamster/clone_data.go:193). A dump taken
		// before the guard and restored at pre-v79 schema therefore gets v79
		// applied on the next store.Open. That works because the mysqldump
		// (admin.go:151-153) excludes no table and keeps its default
		// --add-drop-table, so the dump carries schema_version and the import
		// resets it to the dump's version. That makes this a recurring cleaner,
		// not a one-time cleanup, and is also why the read-side filter in
		// registeredTeamFor cannot retire.
		//
		// Anchored predicate: COLLATE utf8mb4_bin makes it case-sensitive on both
		// MySQL 8.x and MariaDB, matching store.IsAutoTeamName on every value
		// except a trailing newline, where SQL's $ matches and Go's does not
		// (pinned as r-newline in migrate_v79_test.go). Journal
		// rows are inserted BEFORE the UPDATE so a re-run (which finds
		// nothing to blank) adds none. This SQL bypasses the Go store guard by
		// design: it must act on rows the guard never saw.
		Version: 79,
		Name:    "blank-auto-team-names",
		Func:    logBlankedAutoTeamNames,
		Stmts: []string{
			`CREATE TABLE IF NOT EXISTS team_name_cleanup_journal (
				id            BIGINT       NOT NULL AUTO_INCREMENT,
				source_table  VARCHAR(32)  NOT NULL,
				session_id    VARCHAR(64)  NULL,
				agent_name    VARCHAR(64)  NOT NULL DEFAULT '',
				roster_id     VARCHAR(36)  NULL,
				old_team_name VARCHAR(64)  NOT NULL,
				cleaned_at    DATETIME(6)  NOT NULL,
				PRIMARY KEY (id),
				KEY idx_tncj_old (old_team_name)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
			`INSERT INTO team_name_cleanup_journal (source_table, session_id, agent_name, roster_id, old_team_name, cleaned_at)
			 SELECT 'agent_roster', session_id, agent_name, roster_id, team_name, UTC_TIMESTAMP(6)
			   FROM agent_roster
			  WHERE team_name COLLATE utf8mb4_bin REGEXP '^session-[0-9a-f]{8}$'`,
			`INSERT INTO team_name_cleanup_journal (source_table, session_id, agent_name, roster_id, old_team_name, cleaned_at)
			 SELECT 'sessions', session_id, agent_name, NULL, team_name, UTC_TIMESTAMP(6)
			   FROM sessions
			  WHERE team_name COLLATE utf8mb4_bin REGEXP '^session-[0-9a-f]{8}$'`,
			`UPDATE agent_roster SET team_name = ''
			  WHERE team_name COLLATE utf8mb4_bin REGEXP '^session-[0-9a-f]{8}$'`,
			`UPDATE sessions SET team_name = ''
			  WHERE team_name COLLATE utf8mb4_bin REGEXP '^session-[0-9a-f]{8}$'`,
		},
	},
	{
		// outcome-closure (WP7 rev 4, operator rulings R2/R7): replace the
		// dollars-carrying outcome_true_cost_rollup with outcome_closure, a
		// dollar-free (anchor, node) closure of path-purity and taint facts. Inclusive cost becomes a read-time
		// join to outcome_cost_rollup, so no summable inclusive figure is stored
		// (the cross-anchor SUM over the old table double-counted).
		//
		// The old table is RENAMED to archived_v3_outcome_true_cost_rollup, NOT
		// dropped (R7): TEAMSTER_STORE_DSN defaults to the live hub, and a dev
		// binary that migrates it should degrade to a renamed table, not data
		// loss. A later migration (v81) drops the archive. The archive must NOT be
		// granted to grafana_ro — granting a renamed table aborts the grant batch
		// with ERROR 1146 (see grafana-readonly-user.sql, same as archived_v1/v2).
		//
		// Behaviour of a pre-v80 binary against a v80 schema: store.Open refuses
		// it before any rollup pass can run, with "schema v80 is newer than this
		// binary supports" (store.RunMigrations' forward-compat guard,
		// TestMigrateRefusesNewerSchema), so the old rollup never reaches the
		// renamed table.
		//
		// The rename lives in a Func, not Stmts, so it is idempotent: a pre-v80
		// dump restored onto a v80 install recreates outcome_true_cost_rollup and
		// resets schema_version, so this migration re-runs, and a bare RENAME
		// would then fail on the archive already existing. In that case the
		// restored table is left in place (no data is dropped) and the pass logs it.
		Version: 80,
		Name:    "outcome-closure",
		Func:    archiveOutcomeTrueCostRollup,
		Stmts: []string{
			`CREATE TABLE IF NOT EXISTS outcome_closure (
				anchor      VARCHAR(64) NOT NULL,
				node        VARCHAR(64) NOT NULL,
				depth       SMALLINT    NOT NULL,
				pure_dag    TINYINT(1)  NOT NULL,
				dag_depth   SMALLINT    NULL,
				any_rework  TINYINT(1)  NOT NULL,
				rework_hops SMALLINT    NOT NULL DEFAULT 0,
				PRIMARY KEY (anchor, node),
				INDEX idx_oc_node (node),
				INDEX idx_oc_anchor_pure (anchor, pure_dag)
			) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`,
			`DROP TABLE IF EXISTS outcome_true_cost_rollup_new`,
			`DROP TABLE IF EXISTS outcome_true_cost_rollup_old`,
		},
	},
	{
		Version: 81,
		Name:    "roster-backend",
		Stmts: []string{
			`ALTER TABLE agent_roster ADD COLUMN backend VARCHAR(20) NOT NULL DEFAULT ''`,
		},
	},
	{
		// context_breakdown_json holds a per-category context-window breakdown
		// (system prompt, tools, memory, messages, ...) reported by the mod or
		// derived from transcripts: a JSON object stored verbatim, same pattern
		// as statusline_json.
		Version: 82,
		Name:    "gauge-context-breakdown",
		Stmts: []string{
			`ALTER TABLE agent_health_gauge
				ADD COLUMN context_breakdown_json LONGTEXT DEFAULT NULL`,
		},
	},
	{
		// tool_counts_scope says what tool_call_counts_json counts: "agent" is
		// this agent's own calls in this session (read from its transcript),
		// "host" is the Prometheus host+agent_name aggregate used only for an
		// agent with no local transcript. '' (rows written before this column)
		// reads as "agent". Every count stored before this column was the
		// Prometheus host+agent_name aggregate, so existing rows that carry
		// counts are backfilled to "host".
		Version: 83,
		Name:    "gauge-tool-counts-scope",
		Stmts: []string{
			`ALTER TABLE agent_health_gauge
				ADD COLUMN tool_counts_scope VARCHAR(8) NOT NULL DEFAULT ''`,
			`UPDATE agent_health_gauge SET tool_counts_scope = 'host'
				WHERE tool_call_counts_json IS NOT NULL`,
		},
	},
	{
		// model-pricing-2026-12: rate delta from the vendors' pricing pages
		// (2026-12-05): haiku-5-5, fable-5-2, gpt-6.2-astra, gpt-6.2-sol and
		// gpt-6.1-terra, plus the sonnet-5-5 cache-read correction. See
		// store.ModelPricingSeedV2. Idempotent: a re-run is a no-op.
		Version: 84,
		Name:    "model-pricing-2026-12",
		Stmts:   []string{},
		Func:    seedModelPricingV2,
	},
}

// archiveOutcomeTrueCostRollup is v80's idempotent rename of
// outcome_true_cost_rollup to archived_v3_outcome_true_cost_rollup. It renames
// only when the source exists and the destination does not; any other state is
// logged and left alone rather than dropped or overwritten.
func archiveOutcomeTrueCostRollup(ctx context.Context, db *sql.DB) error {
	// The rename is one literal so TestReadonlyGrantsMatchV3Schema, which parses
	// RENAME TABLE out of this file's source, sees the table leave the live set.
	const (
		from   = "outcome_true_cost_rollup"
		to     = "archived_v3_outcome_true_cost_rollup"
		rename = "RENAME TABLE outcome_true_cost_rollup TO archived_v3_outcome_true_cost_rollup"
	)
	exists := func(name string) (bool, error) {
		var n int
		err := db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM information_schema.tables
			  WHERE table_schema = DATABASE() AND table_name = ?`, name).Scan(&n)
		return n > 0, err
	}
	src, err := exists(from)
	if err != nil {
		return err
	}
	dst, err := exists(to)
	if err != nil {
		return err
	}
	switch {
	case !src:
		slog.Info("migration v80 outcome-closure: " + from + " absent, nothing to archive")
	case dst:
		slog.Warn("migration v80 outcome-closure: " + to + " already exists; leaving restored " + from + " in place")
	default:
		if _, err := db.ExecContext(ctx, rename); err != nil {
			return err
		}
		slog.Info("migration v80 outcome-closure: archived " + from + " as " + to)
	}
	return nil
}

// mergeProjectToProduct renames `project` tag rows to `product`, handling the
// unique-index conflict when a `product` stub already exists for the same value.
//
// For each `project` row:
//   - If no `product` row with the same tag_value exists: UPDATE tag_key to 'product'.
//     entity_tags bindings follow automatically (they hold tags.id, not key name).
//   - If a `product` row already exists for that value (the empty-value stub from v26):
//     entity_tags bindings on the project row must be re-pointed to the product row,
//     then the project row is deleted.
//
// Runs under the migrate advisory lock (same as backfillV1ToV3).
func mergeProjectToProduct(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck

	// Collect all `project` rows.
	rows, err := tx.QueryContext(ctx,
		`SELECT id, tag_value FROM tags WHERE tag_key = 'project'`)
	if err != nil {
		return fmt.Errorf("mergeProjectToProduct: query project rows: %w", err)
	}
	type projectRow struct {
		id       int64
		tagValue string
	}
	var projectRows []projectRow
	for rows.Next() {
		var r projectRow
		if err := rows.Scan(&r.id, &r.tagValue); err != nil {
			rows.Close()
			return fmt.Errorf("mergeProjectToProduct: scan: %w", err)
		}
		projectRows = append(projectRows, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("mergeProjectToProduct: rows err: %w", err)
	}

	for _, pr := range projectRows {
		// Check if a product row with the same value already exists.
		var productID int64
		err := tx.QueryRowContext(ctx,
			`SELECT id FROM tags WHERE tag_key = 'product' AND tag_value = ?`,
			pr.tagValue).Scan(&productID)
		if err != nil && err != sql.ErrNoRows {
			return fmt.Errorf("mergeProjectToProduct: lookup product row: %w", err)
		}

		if err == sql.ErrNoRows {
			// No conflict: rename in place. entity_tags bindings follow via tags.id.
			if _, err := tx.ExecContext(ctx,
				`UPDATE tags SET tag_key = 'product' WHERE id = ?`, pr.id); err != nil {
				return fmt.Errorf("mergeProjectToProduct: rename project row %d: %w", pr.id, err)
			}
			slog.Info("mergeProjectToProduct: renamed project row to product",
				"tag_id", pr.id, "tag_value", pr.tagValue)
		} else {
			// Conflict: a product row already exists. Re-point any entity_tags that
			// reference the project row to the product row, then delete the project row.
			if _, err := tx.ExecContext(ctx,
				`UPDATE entity_tags SET tag_id = ? WHERE tag_id = ?`,
				productID, pr.id); err != nil {
				return fmt.Errorf("mergeProjectToProduct: re-point entity_tags for row %d: %w", pr.id, err)
			}
			if _, err := tx.ExecContext(ctx,
				`DELETE FROM tags WHERE id = ?`, pr.id); err != nil {
				return fmt.Errorf("mergeProjectToProduct: delete project row %d: %w", pr.id, err)
			}
			slog.Info("mergeProjectToProduct: merged project row into existing product row",
				"project_tag_id", pr.id, "product_tag_id", productID, "tag_value", pr.tagValue)
		}
	}

	if len(projectRows) == 0 {
		slog.Info("mergeProjectToProduct: no project rows found, nothing to do")
	}
	return tx.Commit()
}

// v1StatusToV3 maps a v1 status (project/goal/task/workitem) to the v3 status
// machine plus any lifecycle/resolution tag the §10 mapping attaches with done.
// The returned tagKey/tagValue is "" when no tag applies.
func v1StatusToV3(v1 string) (status, tagKey, tagValue string) {
	switch v1 {
	case "planning", "open", "pending", "":
		return "pending", "", ""
	case "active", "assigned":
		return "active", "", ""
	case "review":
		return "review", "", ""
	case "blocked":
		return "blocked", "", ""
	case "complete", "achieved":
		return "done", "resolution", "achieved"
	case "abandoned":
		return "done", "resolution", "abandoned"
	case "archived":
		return "done", "lifecycle", "archived"
	default:
		return "pending", "", ""
	}
}

// backfillV1ToV3 reads the v1 tables and writes equivalent v3 Outcome/WorkUnit
// rows, edges, dependencies, and re-pointed tag/event/journal rows. It runs in a
// single transaction and is idempotent: a second run is a no-op because every
// write is INSERT IGNORE keyed on the deterministic v3 id (out-<id> / wu-<id>),
// and the re-point UPDATEs match only rows still carrying a v1 entity_type.
func backfillV1ToV3(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck

	now := time.Now().UTC()

	// applyTag upserts a tag vocabulary row (non-seed) and binds it to a v3
	// entity. Mirrors the store's TagEntity write path, inline so the migration
	// has no dependency on store methods.
	applyTag := func(entityType, entityID, key, val string) error {
		res, e := tx.ExecContext(ctx,
			`INSERT INTO tags (tag_key, tag_value, is_seed, description) VALUES (?, ?, 0, '')
			 ON DUPLICATE KEY UPDATE id = LAST_INSERT_ID(id)`, key, val)
		if e != nil {
			return e
		}
		tagID, e := res.LastInsertId()
		if e != nil {
			return e
		}
		_, e = tx.ExecContext(ctx,
			`INSERT IGNORE INTO entity_tags (entity_type, entity_id, tag_id, source, applied_at)
			 VALUES (?, ?, ?, 'backfill', ?)`, entityType, entityID, tagID, now)
		return e
	}

	// 1. Projects → strategic Outcomes (out-<id>), tagged scope:strategic + project:<name>.
	projRows, err := tx.QueryContext(ctx,
		`SELECT id, name, description, status, focus, origin_host, origin_session, origin_agent FROM projects`)
	if err != nil {
		return fmt.Errorf("backfill read projects: %w", err)
	}
	type projRec struct{ id, name, desc, status, focus, oh, os, oa string }
	var projects []projRec
	for projRows.Next() {
		var p projRec
		if err := projRows.Scan(&p.id, &p.name, &p.desc, &p.status, &p.focus, &p.oh, &p.os, &p.oa); err != nil {
			projRows.Close() //nolint:errcheck
			return err
		}
		projects = append(projects, p)
	}
	projRows.Close() //nolint:errcheck
	if err := projRows.Err(); err != nil {
		return err
	}
	for _, p := range projects {
		oid := "out-" + p.id
		st, tagK, tagV := v1StatusToV3(p.status)
		if _, err := tx.ExecContext(ctx, `
			INSERT IGNORE INTO outcomes (id, title, description, status, prior_status,
				focus, origin_host, origin_session, origin_agent, created_at, updated_at)
			VALUES (?, ?, ?, ?, '', ?, ?, ?, ?, ?, ?)`,
			oid, p.name, p.desc, st, p.focus, p.oh, p.os, p.oa, now, now); err != nil {
			return fmt.Errorf("backfill insert outcome %s: %w", oid, err)
		}
		if err := applyTag("outcome", oid, "scope", "strategic"); err != nil {
			return err
		}
		if p.name != "" {
			if err := applyTag("outcome", oid, "project", p.name); err != nil {
				return err
			}
		}
		if tagK != "" {
			if err := applyTag("outcome", oid, tagK, tagV); err != nil {
				return err
			}
		}
	}

	// 2. Goals → tactical Outcomes (out-<id>), edge from project's outcome, scope:tactical.
	goalRows, err := tx.QueryContext(ctx,
		`SELECT id, title, project_id, description, status, focus, origin_host, origin_session, origin_agent FROM goals`)
	if err != nil {
		return fmt.Errorf("backfill read goals: %w", err)
	}
	type goalRec struct{ id, title, projectID, desc, status, focus, oh, os, oa string }
	var goals []goalRec
	for goalRows.Next() {
		var g goalRec
		if err := goalRows.Scan(&g.id, &g.title, &g.projectID, &g.desc, &g.status, &g.focus, &g.oh, &g.os, &g.oa); err != nil {
			goalRows.Close() //nolint:errcheck
			return err
		}
		goals = append(goals, g)
	}
	goalRows.Close() //nolint:errcheck
	if err := goalRows.Err(); err != nil {
		return err
	}
	for _, g := range goals {
		oid := "out-" + g.id
		st, tagK, tagV := v1StatusToV3(g.status)
		if _, err := tx.ExecContext(ctx, `
			INSERT IGNORE INTO outcomes (id, title, description, status, prior_status,
				focus, origin_host, origin_session, origin_agent, created_at, updated_at)
			VALUES (?, ?, ?, ?, '', ?, ?, ?, ?, ?, ?)`,
			oid, g.title, g.desc, st, g.focus, g.oh, g.os, g.oa, now, now); err != nil {
			return fmt.Errorf("backfill insert goal-outcome %s: %w", oid, err)
		}
		if err := applyTag("outcome", oid, "scope", "tactical"); err != nil {
			return err
		}
		if tagK != "" {
			if err := applyTag("outcome", oid, tagK, tagV); err != nil {
				return err
			}
		}
		// Edge parent(project outcome) → child(goal outcome), only if the parent exists.
		if g.projectID != "" {
			parent := "out-" + g.projectID
			var n int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM outcomes WHERE id = ?`, parent).Scan(&n); err != nil {
				return err
			}
			if n > 0 && parent != oid {
				if _, err := tx.ExecContext(ctx,
					`INSERT IGNORE INTO outcome_edges (parent_id, child_id) VALUES (?, ?)`, parent, oid); err != nil {
					return fmt.Errorf("backfill edge %s→%s: %w", parent, oid, err)
				}
			}
		}
	}

	// 3. Tasks → WorkUnits (wu-<id>), outcome_id = goal's outcome (out-<goal_id>).
	// The v1 tasks table has no agent_id (agents live on work_items); the WorkUnit
	// gets an empty agent_id — assignment isn't carried from v1 tasks.
	taskRows, err := tx.QueryContext(ctx,
		`SELECT id, title, goal_id, description, status, focus, origin_host, origin_session, origin_agent FROM tasks`)
	if err != nil {
		return fmt.Errorf("backfill read tasks: %w", err)
	}
	type taskRec struct{ id, title, goalID, desc, status, focus, oh, os, oa string }
	var tasks []taskRec
	for taskRows.Next() {
		var t taskRec
		if err := taskRows.Scan(&t.id, &t.title, &t.goalID, &t.desc, &t.status, &t.focus, &t.oh, &t.os, &t.oa); err != nil {
			taskRows.Close() //nolint:errcheck
			return err
		}
		tasks = append(tasks, t)
	}
	taskRows.Close() //nolint:errcheck
	if err := taskRows.Err(); err != nil {
		return err
	}
	orphanTasks := 0
	for _, t := range tasks {
		wid := "wu-" + t.id
		outcomeID := "out-" + t.goalID
		// A WorkUnit needs a valid parent outcome (FK). If the task's goal didn't
		// resolve to an outcome (orphan/standalone task), skip it rather than
		// violate the FK — counted (logged below), preserved in archived_v1_tasks
		// by the later rename, recoverable by the operator. NEVER a silent drop.
		if t.goalID == "" {
			orphanTasks++
			continue
		}
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM outcomes WHERE id = ?`, outcomeID).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			orphanTasks++
			continue
		}
		st, tagK, tagV := v1StatusToV3(t.status)
		if _, err := tx.ExecContext(ctx, `
			INSERT IGNORE INTO workunits (id, outcome_id, title, description, status, prior_status,
				agent_id, focus, origin_host, origin_session, origin_agent, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, '', '', ?, ?, ?, ?, ?, ?)`,
			wid, outcomeID, t.title, t.desc, st, t.focus, t.oh, t.os, t.oa, now, now); err != nil {
			return fmt.Errorf("backfill insert workunit %s: %w", wid, err)
		}
		if tagK != "" {
			if err := applyTag("workunit", wid, tagK, tagV); err != nil {
				return err
			}
		}
	}

	// 4. Re-point ancillary rows from v1 entity_type/entity_id to the v3 ids.
	// entity_tags, wms_event_records, wms_journal all key on (entity_type, entity_id).
	// project/goal → outcome with id out-<id>; task/workitem → workunit with id wu-<id>.
	// workitem maps onto its OWN wu-<workitem.id>? No: WorkItems are absorbed into
	// their task's WorkUnit, so a workitem's ancillary rows re-point to wu-<task.id>.
	// We resolve workitem→task via the work_items table before it is renamed.
	//
	// Re-point only when the mapped v3 target actually exists. Projects and goals
	// ALWAYS produce an out-<id> outcome (step 1/2 never skip), so those arms are
	// unconditional. Tasks, however, are SKIPPED for orphans (no resolvable parent
	// goal/outcome — step 3), so wu-<task.id> may not exist; an absorbed workitem
	// whose parent task was orphaned likewise has no target. Guarding on the target
	// keeps orphan-task ancillary rows on their original entity_type='task'/'workitem'
	// — consistent with the archived_v1_* row, recoverable, never moved onto a
	// phantom WorkUnit. (No FK on entity_id would catch the dangling write.)
	//
	// uniqueKeyed tables can collide when a task AND its absorbed workitem carry
	// the same tag (both re-point to wu-<task.id>): the second UPDATE would hit
	// the (entity_type, entity_id, tag_id) PK. For those tables we UPDATE IGNORE
	// (skip the colliding row) then DELETE the genuine collision leftovers — but
	// ONLY rows whose mapped target exists; orphan-task leftovers are preserved.
	repoint := func(table string, uniqueKeyed bool) error {
		ignore := ""
		if uniqueKeyed {
			ignore = "IGNORE "
		}
		// project → outcome, goal → outcome (out-<id> always exists)
		if _, e := tx.ExecContext(ctx,
			`UPDATE `+ignore+table+` SET entity_type='outcome', entity_id=CONCAT('out-', entity_id) WHERE entity_type='project'`); e != nil {
			return fmt.Errorf("repoint %s project: %w", table, e)
		}
		if _, e := tx.ExecContext(ctx,
			`UPDATE `+ignore+table+` SET entity_type='outcome', entity_id=CONCAT('out-', entity_id) WHERE entity_type='goal'`); e != nil {
			return fmt.Errorf("repoint %s goal: %w", table, e)
		}
		// task → workunit, only when wu-<task.id> was actually created (skip orphans)
		if _, e := tx.ExecContext(ctx,
			`UPDATE `+ignore+table+` a SET a.entity_type='workunit', a.entity_id=CONCAT('wu-', a.entity_id)
			 WHERE a.entity_type='task'
			   AND EXISTS (SELECT 1 FROM workunits w WHERE w.id = CONCAT('wu-', a.entity_id))`); e != nil {
			return fmt.Errorf("repoint %s task: %w", table, e)
		}
		// workitem → its task's workunit (wu-<task.id>). Resolve via work_items,
		// and only when that task's WorkUnit exists (skip workitems of orphan tasks).
		if _, e := tx.ExecContext(ctx,
			`UPDATE `+ignore+table+` a JOIN work_items wi ON a.entity_id = wi.id
			 SET a.entity_type='workunit', a.entity_id=CONCAT('wu-', wi.task_id)
			 WHERE a.entity_type='workitem'
			   AND EXISTS (SELECT 1 FROM workunits w WHERE w.id = CONCAT('wu-', wi.task_id))`); e != nil {
			return fmt.Errorf("repoint %s workitem: %w", table, e)
		}
		if uniqueKeyed {
			// Drop v1-typed rows skipped by UPDATE IGNORE on a PK collision — the
			// target binding already exists on the merged entity. Restricted to rows
			// whose mapped target EXISTS, so orphan-task/workitem leftovers (target
			// never created) are preserved rather than silently dropped.
			if _, e := tx.ExecContext(ctx,
				`DELETE a FROM `+table+` a WHERE
				   (a.entity_type IN ('project','goal')
				      AND EXISTS (SELECT 1 FROM outcomes o WHERE o.id = CONCAT('out-', a.entity_id)))
				   OR (a.entity_type='task'
				      AND EXISTS (SELECT 1 FROM workunits w WHERE w.id = CONCAT('wu-', a.entity_id)))
				   OR (a.entity_type='workitem'
				      AND EXISTS (SELECT 1 FROM work_items wi JOIN workunits w ON w.id = CONCAT('wu-', wi.task_id)
				                  WHERE wi.id = a.entity_id))`); e != nil {
				return fmt.Errorf("repoint %s cleanup: %w", table, e)
			}
		}
		return nil
	}
	if err := repoint("entity_tags", true); err != nil {
		return err
	}
	for _, tbl := range []string{"wms_event_records", "wms_journal"} {
		if err := repoint(tbl, false); err != nil {
			return err
		}
	}

	// 5. work_dependencies → entity_dependencies, remapping ids+types both sides.
	//    project/goal→outcome(out-), task→workunit(wu-), workitem→wu-<task.id>.
	// Only insert when BOTH mapped endpoints actually exist as a v3 outcome/workunit.
	// An orphan-task endpoint maps to a wu-<id> that was never created (step 3 skip);
	// inserting such a dependency would leave a real WorkUnit permanently blocked
	// behind a phantom blocker (evaluateUnblock → getEntityStatus errors). The
	// derived table computes the mapped (type,id) once; the outer EXISTS guards
	// drop any edge whose blocker or blocked side has no real v3 row.
	if _, err := tx.ExecContext(ctx, `
		INSERT IGNORE INTO entity_dependencies (blocker_type, blocker_id, blocked_type, blocked_id, created_at)
		SELECT m.blocker_type, m.blocker_id, m.blocked_type, m.blocked_id, ?
		FROM (
			SELECT
				CASE WHEN wd.blocker_type IN ('project','goal') THEN 'outcome'
				     WHEN wd.blocker_type IN ('task','workitem') THEN 'workunit' END AS blocker_type,
				CASE WHEN wd.blocker_type IN ('project','goal') THEN CONCAT('out-', wd.blocker_id)
				     WHEN wd.blocker_type = 'task' THEN CONCAT('wu-', wd.blocker_id)
				     WHEN wd.blocker_type = 'workitem' THEN CONCAT('wu-', (SELECT task_id FROM work_items WHERE id = wd.blocker_id)) END AS blocker_id,
				CASE WHEN wd.blocked_type IN ('project','goal') THEN 'outcome'
				     WHEN wd.blocked_type IN ('task','workitem') THEN 'workunit' END AS blocked_type,
				CASE WHEN wd.blocked_type IN ('project','goal') THEN CONCAT('out-', wd.blocked_id)
				     WHEN wd.blocked_type = 'task' THEN CONCAT('wu-', wd.blocked_id)
				     WHEN wd.blocked_type = 'workitem' THEN CONCAT('wu-', (SELECT task_id FROM work_items WHERE id = wd.blocked_id)) END AS blocked_id
			FROM work_dependencies wd
			WHERE wd.blocker_type IN ('project','goal','task','workitem')
			  AND wd.blocked_type IN ('project','goal','task','workitem')
		) m
		WHERE (
			(m.blocker_type='outcome'  AND EXISTS (SELECT 1 FROM outcomes  o WHERE o.id = m.blocker_id))
			OR (m.blocker_type='workunit' AND EXISTS (SELECT 1 FROM workunits w WHERE w.id = m.blocker_id))
		) AND (
			(m.blocked_type='outcome'  AND EXISTS (SELECT 1 FROM outcomes  o WHERE o.id = m.blocked_id))
			OR (m.blocked_type='workunit' AND EXISTS (SELECT 1 FROM workunits w WHERE w.id = m.blocked_id))
		)`, now); err != nil {
		return fmt.Errorf("backfill dependencies: %w", err)
	}

	// Count WorkItems absorbed (their tags/events folded into the task's WU; no
	// separate WU is created — §10 absorb).
	var workItems int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM work_items`).Scan(&workItems); err != nil {
		return err
	}

	// Prominent, non-silent summary (operator rule: never drop rows silently).
	// orphanTasks are NOT lost — they remain in the v1 tasks table, preserved
	// through the later archived_v1_tasks rename and recoverable.
	slog.Warn("wms v1→v3 backfill complete",
		"projects_migrated", len(projects),
		"goals_migrated", len(goals),
		"tasks_migrated", len(tasks)-orphanTasks,
		"work_items_absorbed", workItems,
		"orphan_tasks_skipped", orphanTasks,
		"orphan_note", "skipped tasks have no resolvable parent goal/outcome; preserved in v1 tasks table (recoverable post-rename)")

	return tx.Commit()
}

// backfillWmsIntervals copies wms_event_records → wms_intervals (kind='state')
// and agent_focus_intervals → wms_intervals (kind='focus'), carries identity
// onto state rows from their contemporaneous focus intervals (§2.3), THEN remaps
// usage_attribution.interval_id from the old wms_event_records.id to the new
// wms_intervals.id (B3-design §3.1 R2). OD-2 R2 (FINAL): both kinds take FRESH
// auto-increment ids — NOT id-preservation. R1 (preserve the state id) was
// REJECTED because the W2 dual-write claims wms_intervals ids 1..N at runtime
// BEFORE this backfill runs, so an explicit-id INSERT would PK-collide on the
// live upgrade path (the dual-written rows already own those ids).
//
// Upgrade-safe: the state/focus INSERTs anti-join on NATURAL identity
// (kind, entity_type, entity_id, started_at), so rows already dual-written
// between v21 and v23 are skipped — no duplicate, no collision. The remap then
// fixes every historical interval_id (which still points at a wms_event_records
// id) to the corresponding new wms_intervals row via the same natural-identity
// 1:1 join, BEFORE the v25 rename archives wms_event_records.
//
// NOT wrapped in a single transaction: re-run safety comes from the NOT EXISTS /
// remap guards, not from atomicity; the whole Func runs while the caller holds
// the teamster_migrate advisory lock, so no concurrent migrate interleaves.
func backfillWmsIntervals(ctx context.Context, db *sql.DB) error {
	// 1. STATE rows — FRESH auto-increment ids (R2). identity_source='direct' when
	//    the source row already had identity, else '' (step 3 fills it). The
	//    anti-join on NATURAL identity (kind='state', entity, started_at) skips
	//    rows already dual-written in the v21→v23 upgrade window AND makes a re-run
	//    a no-op. NO explicit id column — that is the R1 collision R2 avoids.
	stateRes, err := db.ExecContext(ctx, `
		INSERT INTO wms_intervals
			(kind, entity_type, entity_id, state, session_id, agent_name, host,
			 started_at, ended_at, duration_ms, phase, phase_source, assembled_at,
			 cost_usd, cost_tokens, identity_source)
		SELECT 'state', entity_type, entity_id, state, session_id, agent_name, host,
		       started_at, ended_at, duration_ms, phase, phase_source, assembled_at,
		       cost_usd, cost_tokens,
		       CASE WHEN session_id <> '' THEN 'direct' ELSE '' END
		FROM wms_event_records er
		WHERE NOT EXISTS (SELECT 1 FROM wms_intervals wi
		                  WHERE wi.kind = 'state' AND wi.entity_type = er.entity_type
		                    AND wi.entity_id = er.entity_id AND wi.started_at = er.started_at)`)
	if err != nil {
		return fmt.Errorf("backfill state intervals: %w", err)
	}
	stateCopied, _ := stateRes.RowsAffected()

	// 2. FOCUS rows — FRESH ids; state=''; recompute duration_ms for closed rows
	//    (focus intervals never stored it). NOT EXISTS on (kind='focus', session,
	//    entity, started_at) skips already-dual-written rows and makes a re-run a
	//    no-op.
	focusRes, err := db.ExecContext(ctx, `
		INSERT INTO wms_intervals
			(kind, entity_type, entity_id, state, session_id, agent_name, host,
			 started_at, ended_at, duration_ms, identity_source)
		SELECT 'focus', entity_type, entity_id, '', session_id, agent_name, '',
		       started_at, ended_at,
		       CASE WHEN ended_at IS NOT NULL
		            THEN TIMESTAMPDIFF(MICROSECOND, started_at, ended_at) / 1000 ELSE NULL END,
		       'direct'
		FROM agent_focus_intervals afi
		WHERE NOT EXISTS (SELECT 1 FROM wms_intervals wi
		                  WHERE wi.kind = 'focus' AND wi.session_id = afi.session_id
		                    AND wi.entity_type = afi.entity_type AND wi.entity_id = afi.entity_id
		                    AND wi.started_at = afi.started_at)`)
	if err != nil {
		return fmt.Errorf("backfill focus intervals: %w", err)
	}
	focusCopied, _ := focusRes.RowsAffected()

	// 3. Identity-carry (§2.3): for each kind='state' row with empty identity, find
	//    the best-overlapping kind='focus' row over the same entity and inherit its
	//    session_id + (TRIM-normalized, MF-3) agent_name; mark identity_source=
	//    'carried'. Idempotent: the WHERE skips rows already 'direct'/'carried' or
	//    already stamped. ROW_NUMBER() OVER is valid on MySQL 8.0.2+ and MariaDB
	//    10.2+/11.8.
	carryRes, err := db.ExecContext(ctx, `
		UPDATE wms_intervals s
		JOIN (
			SELECT st.id AS state_id, f.session_id, f.agent_name,
			       ROW_NUMBER() OVER (
			         PARTITION BY st.id
			         ORDER BY LEAST(IFNULL(st.ended_at, NOW(6)), IFNULL(f.ended_at, NOW(6)))
			                - GREATEST(st.started_at, f.started_at) DESC
			       ) AS rn
			FROM wms_intervals st
			JOIN wms_intervals f
			  ON f.kind = 'focus'
			 AND f.entity_type = st.entity_type
			 AND f.entity_id   = st.entity_id
			 AND f.started_at  < IFNULL(st.ended_at, NOW(6))
			 AND IFNULL(f.ended_at, NOW(6)) > st.started_at
			 AND f.session_id <> ''
			WHERE st.kind = 'state' AND st.session_id = '' AND st.identity_source <> 'direct'
		) best ON best.state_id = s.id AND best.rn = 1
		SET s.session_id = best.session_id,
		    s.agent_name = TRIM(LEADING '@' FROM best.agent_name),
		    s.identity_source = 'carried'`)
	if err != nil {
		return fmt.Errorf("backfill identity-carry: %w", err)
	}
	carried, _ := carryRes.RowsAffected()

	// 4. REMAP usage_attribution.interval_id (R2): the v20 column holds the OLD
	//    wms_event_records.id. Re-point it at the NEW wms_intervals.id (kind='state')
	//    via the natural-identity 1:1 join, while wms_event_records still exists
	//    (before the v25 rename). After this, interval_id is valid against
	//    wms_intervals and survives the rename — no post-deploy step.
	//
	//    Idempotency under id-space OVERLAP (both tables auto-increment from 1, so a
	//    remapped interval_id can numerically equal an UNRELATED wms_event_records.id):
	//    value alone cannot tell "old event-record pointer" from "already-remapped
	//    interval pointer". We disambiguate by ENTITY — a temporal_join attribution
	//    row's covering interval is always for its OWN entity:
	//      - the event_records join is anchored to ua's own entity (er.entity_type/
	//        entity_id = ua.entity_type/entity_id), so a row can only ever map to an
	//        interval for its own entity;
	//      - the NOT EXISTS guard skips a row whose interval_id ALREADY resolves to a
	//        kind='state' wms_intervals row FOR THAT SAME ENTITY — i.e. genuinely
	//        already remapped. A not-yet-remapped row's interval_id is an event-record
	//        id; for the guard to false-skip it, that numeric id would have to also be
	//        a wms_intervals state id for the SAME entity — in which case the target is
	//        an equivalent interval for that entity anyway, so skipping is harmless.
	//    Result: a re-run (crash retry) touches nothing and never mis-fires.
	remapRes, err := db.ExecContext(ctx, `
		UPDATE usage_attribution ua
		JOIN wms_event_records er
		  ON ua.interval_id = er.id
		 AND er.entity_type = ua.entity_type AND er.entity_id = ua.entity_id
		JOIN wms_intervals wi
		  ON wi.kind = 'state' AND wi.entity_type = er.entity_type
		 AND wi.entity_id = er.entity_id AND wi.started_at = er.started_at
		SET ua.interval_id = wi.id
		WHERE ua.interval_id <> 0
		  AND NOT EXISTS (SELECT 1 FROM wms_intervals done
		                  WHERE done.id = ua.interval_id AND done.kind = 'state'
		                    AND done.entity_type = ua.entity_type
		                    AND done.entity_id = ua.entity_id)`)
	if err != nil {
		return fmt.Errorf("backfill remap interval_id: %w", err)
	}
	remapped, _ := remapRes.RowsAffected()

	slog.Warn("wms_intervals backfill complete",
		"state_rows_copied", stateCopied,
		"focus_rows_copied", focusCopied,
		"identity_carried", carried,
		"interval_id_remapped", remapped,
		"note", "R2: fresh ids both kinds (dual-write-safe); interval_id remapped old event_records.id → new wms_intervals.id before v25 rename")

	return nil
}

// migrationStep is a single named version step. All statements within a step
// run in order; failure aborts the migration and the version is NOT recorded.
// Func, if non-nil, runs after all Stmts succeed and may perform data
// transformations that require Go logic rather than plain DDL.
type migrationStep struct {
	Version int
	Name    string
	Stmts   []string
	Func    func(ctx context.Context, db *sql.DB) error
}

// migrateLockName is the MySQL named lock that serializes migrate() across the
// several processes that open the store concurrently at install/boot (hookd,
// wms-mcp, classify, rollup, and the explicit `teamster store migrate` step).
const migrateLockName = "teamster_migrate"

// migrateLockTimeout is how long a losing caller waits for the winner to finish
// migrating before giving up. Migrations are small DDL; a generous bound still
// fails loudly rather than hanging a process forever.
const migrateLockTimeout = 30 * time.Second

// highestKnownVersion returns the largest Version among the migration steps
// this binary ships — the schema version it can bring a database up to.
func highestKnownVersion() int {
	max := 0
	for _, step := range migrations {
		if step.Version > max {
			max = step.Version
		}
	}
	return max
}

// migrate brings db to current schema. The schema_version table tracks which
// steps have already been applied. Idempotent: running against a current
// schema is a no-op.
//
// Concurrency: several processes call this against the same database within a
// few milliseconds at install/boot. MySQL DDL is not transactional and the
// loop is not atomic, so two callers could otherwise both see a version as
// unapplied and both run its (non-idempotent) statements — the loser hitting
// "Error 1060 Duplicate column". To prevent that we serialize the whole run
// behind a MySQL named advisory lock held on a single pinned connection: the
// winner migrates while losers block on GET_LOCK, then proceed and find every
// version already recorded (the version scan happens after the lock is held,
// so it observes the winner's committed rows).
func migrate(ctx context.Context, db *sql.DB) error {
	// Pin one connection for the whole run: GET_LOCK/RELEASE_LOCK are
	// connection-scoped, and the migration statements must run on the same
	// connection that holds the lock.
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("acquire migrate connection: %w", err)
	}
	defer conn.Close() //nolint:errcheck

	var locked sql.NullInt64
	if err := conn.QueryRowContext(ctx,
		`SELECT GET_LOCK(?, ?)`, migrateLockName, int(migrateLockTimeout.Seconds()),
	).Scan(&locked); err != nil {
		return fmt.Errorf("acquire migrate lock: %w", err)
	}
	// GET_LOCK returns 1 on success, 0 on timeout, NULL on error (e.g. killed).
	if !locked.Valid || locked.Int64 != 1 {
		return fmt.Errorf("acquire migrate lock %q: timed out after %s (another migration in progress)", migrateLockName, migrateLockTimeout)
	}
	// Release on every exit path, including error and panic. Use a fresh
	// context: the caller's ctx may already be done by the time we unwind.
	defer func() {
		relCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, relErr := conn.ExecContext(relCtx, `SELECT RELEASE_LOCK(?)`, migrateLockName); relErr != nil {
			slog.Warn("release migrate lock failed", "lock", migrateLockName, "error", relErr)
		}
	}()

	return runMigrations(ctx, conn, db)
}

// runMigrations applies every unapplied step. conn is the pinned connection the
// caller holds the migrate advisory lock on; the schema_version reads/writes and
// the per-step DDL run on it. db is the original pool, passed to a step's Func
// (e.g. the v1→v3 backfill) which opens its own statements — that is still
// serialized because losers block at GET_LOCK on conn. Reading schema_version
// here (after the lock is held) is what lets a waiting loser no-op: it sees the
// winner's recorded versions.
func runMigrations(ctx context.Context, conn *sql.Conn, db *sql.DB) error {
	if _, err := conn.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS schema_version (
			version INT NOT NULL PRIMARY KEY,
			name    VARCHAR(128) NOT NULL,
			applied_at DATETIME(6) NOT NULL
		) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`); err != nil {
		return fmt.Errorf("create schema_version: %w", err)
	}
	applied := map[int]bool{}
	maxApplied := 0
	rows, err := conn.QueryContext(ctx, `SELECT version FROM schema_version`)
	if err != nil {
		return fmt.Errorf("list schema_version: %w", err)
	}
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			rows.Close() //nolint:errcheck
			return err
		}
		applied[v] = true
		if v > maxApplied {
			maxApplied = v
		}
	}
	rows.Close() //nolint:errcheck
	if err := rows.Err(); err != nil {
		return err
	}
	// Forward-compatibility guard: refuse to run against a database whose schema
	// was written by a newer binary. Applying only the steps we know would leave
	// us operating against a schema we don't understand (hub/remote skew or a
	// post-downgrade case), so fail loudly instead.
	if highest := highestKnownVersion(); maxApplied > highest {
		return fmt.Errorf("database schema v%d is newer than this binary supports (v%d) — upgrade the binary", maxApplied, highest)
	}
	for _, step := range migrations {
		if applied[step.Version] {
			continue
		}
		for _, stmt := range step.Stmts {
			if err := execMigrationStmt(ctx, conn, stmt); err != nil {
				return fmt.Errorf("apply v%d %s: %w", step.Version, step.Name, err)
			}
		}
		if step.Func != nil {
			if err := step.Func(ctx, db); err != nil {
				return fmt.Errorf("migration %d %s func: %w", step.Version, step.Name, err)
			}
		}
		if _, err := conn.ExecContext(ctx,
			`INSERT INTO schema_version (version, name, applied_at) VALUES (?, ?, UTC_TIMESTAMP(6))`,
			step.Version, step.Name,
		); err != nil {
			return fmt.Errorf("record v%d: %w", step.Version, err)
		}
	}
	return nil
}

// execMigrationStmt runs one migration statement. For an ALTER TABLE whose only
// clauses are ADD COLUMN, it first drops any clause whose column already exists
// (checked via information_schema, which is identical on MySQL and MariaDB) and
// runs only the remaining clauses — so a re-run, or a step that partially
// applied before a crash, is a no-op instead of a duplicate-column error. The
// advisory lock already prevents the concurrent race; this is defense-in-depth.
//
// Portability: we use an information_schema column-exists guard rather than
// MariaDB's `ADD COLUMN IF NOT EXISTS` (not valid on MySQL < 8.0.29) or catching
// a backend error number. Non-ADD-COLUMN statements run unchanged.
//
// Per-statement atomicity assumption: the partial-rewrite path below rebuilds a
// multi-ADD ALTER from ONLY the clauses whose columns are still missing. This is
// correct for every current migration because a multi-ADD-COLUMN ALTER TABLE is
// atomic per statement on both MySQL and MariaDB — either all its columns land
// or none do, so a crash never leaves a strict SUBSET of the columns present.
// The guard therefore only ever sees "all present" (skip) or "none present"
// (re-run the whole statement verbatim); a mixed subset cannot occur.
//
// FUTURE RISK: this breaks if a single ADD-COLUMN ALTER ever mixes a column name
// that ALSO exists from an earlier migration AND a later clause whose `AFTER`
// target is one of the missing columns in the same statement. Then the rebuilt
// ALTER would contain only the missing clauses, and an `AFTER <col>` referencing
// a clause we dropped would dangle (unknown column) or reorder unexpectedly. No
// current migration has overlapping column names across statements, so this path
// is safe today; a future migration that does must not rely on this rewrite.
func execMigrationStmt(ctx context.Context, conn *sql.Conn, stmt string) error {
	table, clauses, ok := parseAddColumnAlter(stmt)
	if !ok {
		_, err := conn.ExecContext(ctx, stmt)
		return err
	}
	var missing []string
	for _, c := range clauses {
		exists, err := columnExists(ctx, conn, table, c.column)
		if err != nil {
			return err
		}
		if !exists {
			missing = append(missing, c.clause)
		}
	}
	if len(missing) == 0 {
		return nil // every target column already present
	}
	rebuilt := fmt.Sprintf("ALTER TABLE %s %s", table, strings.Join(missing, ",\n"))
	_, err := conn.ExecContext(ctx, rebuilt)
	return err
}

// columnExists reports whether table has column in the current schema.
// Delegates to mysqlSchemaInspector (schema_inspector.go) — same
// information_schema query, same error text; this is now just the guard's
// entry point rather than owning the query.
func columnExists(ctx context.Context, conn *sql.Conn, table, column string) (bool, error) {
	return mysqlSchemaInspector{q: conn}.ColumnExists(ctx, table, column)
}

type addColumnClause struct {
	column string // the column name being added
	clause string // the full clause, e.g. "ADD COLUMN x INT NOT NULL DEFAULT 0 AFTER y"
}

// parseAddColumnAlter returns the table and the per-column ADD COLUMN clauses if
// stmt is an ALTER TABLE whose every comma-separated clause is ADD COLUMN. It
// reports ok=false for any other statement (a mixed ALTER with DROP/MODIFY/ADD
// INDEX, a non-ALTER, or anything it can't confidently parse) so such statements
// run verbatim — we only special-case the shape we can rewrite safely.
func parseAddColumnAlter(stmt string) (table string, clauses []addColumnClause, ok bool) {
	// Normalize whitespace to single spaces for prefix matching; keep a trimmed
	// copy for splitting clauses.
	flat := strings.Join(strings.Fields(stmt), " ")
	const prefix = "ALTER TABLE "
	if !strings.HasPrefix(strings.ToUpper(flat), prefix) {
		return "", nil, false
	}
	rest := flat[len(prefix):]
	// Table name is the first token (no backtick-quoted names are used here).
	sp := strings.IndexByte(rest, ' ')
	if sp < 0 {
		return "", nil, false
	}
	table = rest[:sp]
	body := strings.TrimSpace(rest[sp+1:])

	// Split into clauses on TOP-LEVEL commas only: commas inside parentheses
	// (e.g. DECIMAL(14,6), ENUM('a','b')) belong to a column type, not a clause
	// boundary. Quotes are tracked so a comma inside a string default is also
	// ignored.
	for _, raw := range splitTopLevel(body) {
		clause := strings.TrimSpace(raw)
		up := strings.ToUpper(clause)
		if !strings.HasPrefix(up, "ADD COLUMN ") {
			return "", nil, false // a non-ADD-COLUMN clause → don't rewrite
		}
		fields := strings.Fields(clause)
		if len(fields) < 3 {
			return "", nil, false
		}
		clauses = append(clauses, addColumnClause{column: fields[2], clause: clause})
	}
	if len(clauses) == 0 {
		return "", nil, false
	}
	return table, clauses, true
}

// splitTopLevel splits s on commas that are not inside parentheses or single
// quotes, so a comma within DECIMAL(14,6) or a quoted DEFAULT does not break a
// clause. A doubled ” inside a quoted string is a literal quote (SQL escaping).
func splitTopLevel(s string) []string {
	var parts []string
	depth := 0
	inQuote := false
	start := 0
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c == '\'':
			if inQuote && i+1 < len(s) && s[i+1] == '\'' {
				i++ // skip the escaped quote
				continue
			}
			inQuote = !inQuote
		case inQuote:
			// inside a string: ignore structural characters
		case c == '(':
			depth++
		case c == ')':
			if depth > 0 {
				depth--
			}
		case c == ',' && depth == 0:
			parts = append(parts, s[start:i])
			start = i + 1
		}
	}
	parts = append(parts, s[start:])
	return parts
}

// logBlankedAutoTeamNames reports what migration v79 did, from its own journal:
// per-table counts and the distinct values blanked, or an explicit "nothing to
// do". On the host where it matters the journal and this line are the only
// record that exists, so the no-op case is logged rather than silent.
func logBlankedAutoTeamNames(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx,
		`SELECT source_table, COUNT(*), COUNT(DISTINCT old_team_name) FROM team_name_cleanup_journal GROUP BY source_table`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var attrs []any
	for rows.Next() {
		var tbl string
		var n, distinct int
		if err := rows.Scan(&tbl, &n, &distinct); err != nil {
			return err
		}
		attrs = append(attrs, tbl+"_blanked", n, tbl+"_distinct_values", distinct)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(attrs) == 0 {
		slog.Info("migration v79 blank-auto-team-names: nothing to do (no auto-shaped team names found)")
		return nil
	}
	slog.Info("migration v79 blank-auto-team-names: blanked harness auto team names; see team_name_cleanup_journal for each value", attrs...)
	return nil
}
