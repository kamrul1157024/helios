package store

import (
	"database/sql"
	"fmt"

	_ "modernc.org/sqlite"
)

type Store struct {
	db *sql.DB
}

func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", path+"?_pragma=journal_mode(wal)&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}

	// An in-memory database lives inside its connection, so a second pooled
	// connection would open a separate, empty one. Pin the pool to a single
	// connection to keep concurrent callers on the same database.
	if path == ":memory:" {
		db.SetMaxOpenConns(1)
	}

	if err := db.Ping(); err != nil {
		return nil, fmt.Errorf("ping sqlite: %w", err)
	}

	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		return nil, fmt.Errorf("migrate: %w", err)
	}

	return s, nil
}

func (s *Store) Close() error {
	return s.db.Close()
}

func (s *Store) migrate() error {
	// Asked before anything is created, because everything below is written
	// with IF NOT EXISTS and a database that has been upgraded is
	// indistinguishable from a new one by the time the loop has run. The
	// sessions table is the one every version of Helios has had, so its absence
	// means no daemon has ever opened this file. See seedNewDatabase.
	brandNew := !s.hasTable("sessions")

	migrations := []string{
		`CREATE TABLE IF NOT EXISTS notifications (
			id TEXT PRIMARY KEY,
			source TEXT NOT NULL DEFAULT 'claude',
			source_session TEXT NOT NULL,
			cwd TEXT NOT NULL DEFAULT '',
			type TEXT NOT NULL,
			status TEXT NOT NULL DEFAULT 'pending',
			title TEXT,
			detail TEXT,
			payload TEXT,
			response TEXT,
			resolved_at TEXT,
			resolved_source TEXT,
			created_at TEXT NOT NULL DEFAULT (datetime('now'))
		)`,
		`CREATE TABLE IF NOT EXISTS sessions (
			session_id TEXT PRIMARY KEY,
			source TEXT NOT NULL DEFAULT 'claude',
			cwd TEXT NOT NULL,
			project TEXT,
			transcript_path TEXT,
			model TEXT,
			status TEXT NOT NULL DEFAULT 'active',
			last_event TEXT,
			last_event_at TEXT,
			last_user_message TEXT,
			pinned INTEGER NOT NULL DEFAULT 0,
			created_at TEXT NOT NULL DEFAULT (datetime('now')),
			ended_at TEXT
		)`,
		`CREATE INDEX IF NOT EXISTS idx_sessions_status ON sessions(status)`,
		`CREATE INDEX IF NOT EXISTS idx_sessions_source ON sessions(source)`,
		`CREATE TABLE IF NOT EXISTS subagents (
			agent_id TEXT PRIMARY KEY,
			parent_session_id TEXT NOT NULL,
			agent_type TEXT,
			description TEXT,
			status TEXT NOT NULL DEFAULT 'active',
			transcript_path TEXT,
			created_at TEXT NOT NULL DEFAULT (datetime('now')),
			ended_at TEXT
		)`,
		`CREATE INDEX IF NOT EXISTS idx_subagents_parent ON subagents(parent_session_id)`,
		`CREATE TABLE IF NOT EXISTS devices (
			kid TEXT PRIMARY KEY,
			name TEXT NOT NULL DEFAULT '',
			public_key TEXT NOT NULL,
			status TEXT NOT NULL DEFAULT 'pending',
			platform TEXT NOT NULL DEFAULT '',
			browser TEXT NOT NULL DEFAULT '',
			last_seen_at TEXT,
			created_at TEXT NOT NULL DEFAULT (datetime('now'))
		)`,
		// Migration: add platform/browser columns if missing (for existing DBs)
		`CREATE TABLE IF NOT EXISTS _migrations (id TEXT PRIMARY KEY)`,
		`CREATE INDEX IF NOT EXISTS idx_notifications_status ON notifications(status)`,
		`CREATE INDEX IF NOT EXISTS idx_notifications_type ON notifications(type)`,
		`CREATE INDEX IF NOT EXISTS idx_notifications_source_session ON notifications(source_session)`,
		`CREATE INDEX IF NOT EXISTS idx_devices_status ON devices(status)`,
		`CREATE TABLE IF NOT EXISTS push_subscriptions (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			endpoint TEXT NOT NULL UNIQUE,
			p256dh TEXT NOT NULL,
			auth TEXT NOT NULL,
			device_kid TEXT,
			created_at TEXT NOT NULL DEFAULT (datetime('now'))
		)`,
		`CREATE TABLE IF NOT EXISTS pairing_tokens (
			token TEXT PRIMARY KEY,
			status TEXT NOT NULL DEFAULT 'pending',
			claimed_by TEXT,
			expires_at TEXT NOT NULL,
			created_at TEXT NOT NULL DEFAULT (datetime('now'))
		)`,
		`CREATE INDEX IF NOT EXISTS idx_pairing_tokens_status ON pairing_tokens(status)`,
		`CREATE TABLE IF NOT EXISTS reviewed_files (
			root TEXT NOT NULL,
			base TEXT NOT NULL,
			path TEXT NOT NULL,
			reviewed_at TEXT NOT NULL DEFAULT (datetime('now')),
			PRIMARY KEY (root, base, path)
		)`,
	}

	for _, m := range migrations {
		if _, err := s.db.Exec(m); err != nil {
			return fmt.Errorf("exec migration: %w", err)
		}
	}

	// Terminated is the one archival state now, so every archived session has
	// to be filed as terminated before the drop below takes the column away.
	//
	// Deliberately not an entry in the loop underneath, which throws away every
	// error: an UPDATE that failed there would still be recorded as done, and
	// the drop on the next line would destroy the rows it was meant to save.
	if err := s.promoteArchivedToTerminated(); err != nil {
		return fmt.Errorf("promote archived sessions: %w", err)
	}

	// Column migrations for existing DBs
	columnMigrations := []struct {
		id  string
		sql string
	}{
		{"add_devices_platform", `ALTER TABLE devices ADD COLUMN platform TEXT NOT NULL DEFAULT ''`},
		{"add_devices_browser", `ALTER TABLE devices ADD COLUMN browser TEXT NOT NULL DEFAULT ''`},
		{"migrate_hook_sessions_to_sessions", `INSERT OR IGNORE INTO sessions (session_id, source, cwd, project, status, last_event, last_event_at, created_at)
			SELECT claude_session_id, 'claude', cwd, '', 'ended', last_event, last_event_at, created_at
			FROM hook_sessions WHERE EXISTS (SELECT 1 FROM sqlite_master WHERE type='table' AND name='hook_sessions')`},
		{"add_sessions_last_user_message", `ALTER TABLE sessions ADD COLUMN last_user_message TEXT`},
		{"add_sessions_pinned", `ALTER TABLE sessions ADD COLUMN pinned INTEGER NOT NULL DEFAULT 0`},
		{"add_sessions_archived", `ALTER TABLE sessions ADD COLUMN archived INTEGER NOT NULL DEFAULT 0`},
		{"add_sessions_title", `ALTER TABLE sessions ADD COLUMN title TEXT`},
		{"create_settings_table", `CREATE TABLE IF NOT EXISTS settings (key TEXT PRIMARY KEY, value TEXT NOT NULL)`},
		{"drop_sessions_tmux_pane", `ALTER TABLE sessions DROP COLUMN tmux_pane`},
		{"drop_sessions_tmux_pid", `ALTER TABLE sessions DROP COLUMN tmux_pid`},
		{"add_sessions_autotitle_attempts", `ALTER TABLE sessions ADD COLUMN autotitle_attempts INTEGER NOT NULL DEFAULT 0`},
		{"add_sessions_managed", `ALTER TABLE sessions ADD COLUMN managed INTEGER NOT NULL DEFAULT 0`},
		{"add_sessions_permission_mode", `ALTER TABLE sessions ADD COLUMN permission_mode TEXT`},
		{"add_sessions_resume_id", `ALTER TABLE sessions ADD COLUMN resume_id TEXT`},
		// Lower sorts first, and it goes negative: a new session takes one less
		// than the smallest, which puts it on top without renumbering the rest.
		{"add_sessions_sort_order", `ALTER TABLE sessions ADD COLUMN sort_order INTEGER NOT NULL DEFAULT 0`},
		{"drop_sessions_managed", `ALTER TABLE sessions DROP COLUMN managed`},
		// When a human last looked at the session, as opposed to when its agent
		// last did something. Eviction needs the first, and last_event_at only
		// answers the second.
		{"add_sessions_last_interacted_at", `ALTER TABLE sessions ADD COLUMN last_interacted_at TEXT`},
		{"drop_sessions_archived", `ALTER TABLE sessions DROP COLUMN archived`},
		{"create_groups_table", `CREATE TABLE IF NOT EXISTS groups (
			key      TEXT PRIMARY KEY,
			name     TEXT NOT NULL,
			position INTEGER NOT NULL
		)`},
		{"add_sessions_groups", `ALTER TABLE sessions ADD COLUMN groups TEXT`},
		// Groups became a tree: a group knows its own parent, and a session
		// hangs off one node rather than carrying the whole path. Storing the
		// nesting on the session forced two same-named siblings into one group
		// and let a single group render at two depths. Nothing shipped on the
		// first shape, so it is replaced rather than migrated.
		{"drop_groups_flat", `DROP TABLE IF EXISTS groups`},
		{"create_groups_tree", `CREATE TABLE IF NOT EXISTS groups (
			key        TEXT PRIMARY KEY,
			name       TEXT NOT NULL,
			parent_key TEXT REFERENCES groups(key) ON DELETE SET NULL,
			position   INTEGER NOT NULL
		)`},
		{"add_sessions_group_key", `ALTER TABLE sessions ADD COLUMN group_key TEXT`},
		{"drop_sessions_groups", `ALTER TABLE sessions DROP COLUMN groups`},
		// A saved prompt with something that decides when it runs. See
		// docs/specs/55-scheduled-runs.md.
		{"create_schedules", `CREATE TABLE IF NOT EXISTS schedules (
			id              TEXT PRIMARY KEY,
			name            TEXT NOT NULL,
			kind            TEXT NOT NULL DEFAULT 'timer',
			enabled         INTEGER NOT NULL DEFAULT 1,
			cron            TEXT NOT NULL DEFAULT '',
			tz              TEXT NOT NULL DEFAULT '',
			run_at          TEXT NOT NULL DEFAULT '',
			after_id        TEXT NOT NULL DEFAULT '',
			after_when      TEXT NOT NULL DEFAULT '',
			after_session   TEXT NOT NULL DEFAULT '',
			mode            TEXT NOT NULL DEFAULT 'new',
			prompt          TEXT NOT NULL DEFAULT '',
			cwd             TEXT NOT NULL DEFAULT '',
			provider        TEXT NOT NULL DEFAULT '',
			model           TEXT NOT NULL DEFAULT '',
			permission_mode TEXT NOT NULL DEFAULT '',
			target_session  TEXT NOT NULL DEFAULT '',
			check_cmd       TEXT NOT NULL DEFAULT '',
			check_file      TEXT NOT NULL DEFAULT '',
			check_args      TEXT NOT NULL DEFAULT '',
			check_match     TEXT NOT NULL DEFAULT '',
			next_run_at     TEXT NOT NULL DEFAULT '',
			last_fired_at   TEXT NOT NULL DEFAULT '',
			last_session_id TEXT NOT NULL DEFAULT '',
			last_status     TEXT NOT NULL DEFAULT '',
			last_error      TEXT NOT NULL DEFAULT '',
			done_at         TEXT NOT NULL DEFAULT '',
			last_check_at   TEXT NOT NULL DEFAULT '',
			last_check_exit INTEGER,
			last_check_out  TEXT NOT NULL DEFAULT '',
			fail_streak     INTEGER NOT NULL DEFAULT 0,
			failing_since   TEXT NOT NULL DEFAULT '',
			fires_today     INTEGER NOT NULL DEFAULT 0,
			fires_day       TEXT NOT NULL DEFAULT '',
			created_at      TEXT NOT NULL
		)`},
		{"create_schedules_due_index",
			`CREATE INDEX IF NOT EXISTS idx_schedules_due ON schedules(enabled, next_run_at)`},
		// Which schedule started a session, so the sidebar can leave the
		// clock's work out and the runs list can show only it.
		{"add_sessions_schedule_id", `ALTER TABLE sessions ADD COLUMN schedule_id TEXT`},

		// Channels: several sessions and the person, with one conversation
		// running through them. See docs/specs/60-group-chat.md.
		{"create_channels", `CREATE TABLE IF NOT EXISTS channels (
			id         TEXT PRIMARY KEY,
			name       TEXT NOT NULL DEFAULT '',
			created_by TEXT NOT NULL DEFAULT 'user',
			created_at TEXT NOT NULL DEFAULT (datetime('now'))
		)`},
		{"create_channel_members", `CREATE TABLE IF NOT EXISTS channel_members (
			channel_id TEXT NOT NULL REFERENCES channels(id) ON DELETE CASCADE,
			session_id TEXT NOT NULL,
			muted      INTEGER NOT NULL DEFAULT 0,
			joined_at  TEXT NOT NULL DEFAULT (datetime('now')),
			PRIMARY KEY (channel_id, session_id)
		)`},
		// seq, not a timestamp, is what orders a conversation: three messages
		// posted in the same millisecond have an order, and a receipt is a
		// message id compared with `>`, which has to mean "after".
		{"create_channel_messages", `CREATE TABLE IF NOT EXISTS channel_messages (
			seq        INTEGER PRIMARY KEY AUTOINCREMENT,
			id         TEXT UNIQUE,
			channel_id TEXT NOT NULL REFERENCES channels(id) ON DELETE CASCADE,
			author     TEXT NOT NULL,
			body       TEXT NOT NULL,
			urgent     INTEGER NOT NULL DEFAULT 0,
			created_at TEXT NOT NULL DEFAULT (datetime('now'))
		)`},
		{"create_channel_messages_index",
			`CREATE INDEX IF NOT EXISTS idx_channel_messages ON channel_messages(channel_id, id)`},
		{"create_channel_receipts", `CREATE TABLE IF NOT EXISTS channel_receipts (
			channel_id TEXT NOT NULL REFERENCES channels(id) ON DELETE CASCADE,
			reader     TEXT NOT NULL,
			last_read  TEXT NOT NULL DEFAULT '',
			PRIMARY KEY (channel_id, reader)
		)`},
		// A closed conversation: still readable, but it takes no more messages
		// and delivers nothing. What shortens the list without destroying what
		// was said.
		{"add_channels_archived", `ALTER TABLE channels ADD COLUMN archived INTEGER NOT NULL DEFAULT 0`},
		// Threads, one layer deep. Empty for a message on the channel's spine,
		// and otherwise the id of the message the thread hangs off — never the
		// id of another reply, so there is no second level to render.
		{"add_channel_messages_thread_root",
			`ALTER TABLE channel_messages ADD COLUMN thread_root TEXT NOT NULL DEFAULT ''`},
		{"create_channel_messages_thread_index",
			`CREATE INDEX IF NOT EXISTS idx_channel_messages_thread
			 ON channel_messages(channel_id, thread_root, seq)`},
		// Who a message named. Resolved once when it is posted and stored, so
		// that regenerating a session's title cannot silently un-address what
		// was already said to it.
		{"create_channel_mentions", `CREATE TABLE IF NOT EXISTS channel_mentions (
			channel_id TEXT NOT NULL REFERENCES channels(id) ON DELETE CASCADE,
			message_id TEXT NOT NULL,
			reader     TEXT NOT NULL,
			PRIMARY KEY (channel_id, message_id, reader)
		)`},
		{"create_channel_mentions_index",
			`CREATE INDEX IF NOT EXISTS idx_channel_mentions ON channel_mentions(channel_id, reader)`},

		// A session that began with another session's conversation. See
		// docs/specs/64-session-forking.md.
		//
		// forked_from rather than parent_session_id: that name already means the
		// Task tool's children over in subagents, and one name for two
		// hierarchies is a trap for whoever greps next.
		{"add_sessions_forked_from",
			`ALTER TABLE sessions ADD COLUMN forked_from TEXT NOT NULL DEFAULT ''`},
		{"add_sessions_forked_at", `ALTER TABLE sessions ADD COLUMN forked_at TEXT`},
		{"add_sessions_fork_workspace",
			`ALTER TABLE sessions ADD COLUMN fork_workspace TEXT NOT NULL DEFAULT ''`},
		{"create_sessions_forked_from_index",
			`CREATE INDEX IF NOT EXISTS idx_sessions_forked_from ON sessions(forked_from)`},
		// The terminal a session runs in when it is not its own. /clear starts
		// a new conversation in the host the old one was named for, so the
		// host id and the session id part ways.
		{"add_sessions_terminal_id", `ALTER TABLE sessions ADD COLUMN terminal_id TEXT NOT NULL DEFAULT ''`},
	}

	for _, cm := range columnMigrations {
		var exists int
		s.db.QueryRow(`SELECT COUNT(*) FROM _migrations WHERE id = ?`, cm.id).Scan(&exists)
		if exists > 0 {
			continue
		}
		// Ignore error — column may already exist from fresh schema
		s.db.Exec(cm.sql)
		s.db.Exec(`INSERT OR IGNORE INTO _migrations (id) VALUES (?)`, cm.id)
	}

	// After the loop: the settings table is created in it.
	if brandNew {
		if err := s.seedNewDatabase(); err != nil {
			return fmt.Errorf("seed new database: %w", err)
		}
	}

	return nil
}

func (s *Store) hasTable(name string) bool {
	var found string
	s.db.QueryRow(`SELECT name FROM sqlite_master WHERE type = 'table' AND name = ?`, name).Scan(&found)
	return found != ""
}

// The settings a first run starts with, as opposed to the ones absence implies.
//
// Written once, on a database no daemon has opened before. A migration would
// not do: migrations run on upgrade too, and this is the difference between
// choosing a default for new installs and reaching into the settings of people
// who have been running Helios for months.
//
// Only autotitle for now. It costs a Haiku call per session — about a tenth of
// a cent — which is cheap enough to be worth having on out of the box and not
// cheap enough to switch on behind someone's back.
func (s *Store) seedNewDatabase() error {
	_, err := s.db.Exec(`INSERT OR IGNORE INTO settings (key, value) VALUES ('autotitle.enabled', 'true')`)
	return err
}

// promoteArchivedToTerminated files every archived session as terminated, which
// is what archiving always meant. It does nothing once the column is gone, and
// running it twice changes nothing the first run did not already change.
func (s *Store) promoteArchivedToTerminated() error {
	has, err := s.hasColumn("sessions", "archived")
	if err != nil {
		return err
	}
	if !has {
		return nil
	}
	_, err = s.db.Exec(`UPDATE sessions
		   SET status = 'terminated',
		       ended_at = COALESCE(ended_at, datetime('now'))
		 WHERE archived = 1`)
	return err
}

func (s *Store) hasColumn(table, column string) (bool, error) {
	rows, err := s.db.Query(`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return false, fmt.Errorf("read %s columns: %w", table, err)
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return false, fmt.Errorf("scan %s column: %w", table, err)
		}
		if name == column {
			return true, rows.Err()
		}
	}
	return false, rows.Err()
}
