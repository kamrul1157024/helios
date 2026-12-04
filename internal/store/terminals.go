package store

import (
	"database/sql"
	"fmt"
)

// ClearedEvent is the last event of a session whose agent ended it with /clear.
// The agent does not exit: it starts a new conversation in the same terminal.
const ClearedEvent = "SessionEnd:clear"

// BindTerminal records that a session runs in a terminal named for another
// session, which is what /clear leaves behind.
func (s *Store) BindTerminal(sessionID, terminalID string) error {
	if _, err := s.db.Exec(
		`UPDATE sessions SET terminal_id = ? WHERE session_id = ?`, terminalID, sessionID,
	); err != nil {
		return fmt.Errorf("bind %s to terminal %s: %w", sessionID, terminalID, err)
	}
	return nil
}

// TerminalBindings maps each session that is not terminated and runs in
// another session's terminal to that terminal's id.
func (s *Store) TerminalBindings() (map[string]string, error) {
	rows, err := s.db.Query(
		`SELECT session_id, terminal_id FROM sessions
		  WHERE terminal_id != '' AND terminal_id != session_id AND status != 'terminated'`)
	if err != nil {
		return nil, fmt.Errorf("list terminal bindings: %w", err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var sessionID, terminalID string
		if err := rows.Scan(&sessionID, &terminalID); err != nil {
			return nil, fmt.Errorf("scan terminal binding: %w", err)
		}
		out[sessionID] = terminalID
	}
	return out, rows.Err()
}

// TerminalInUse reports whether a live conversation still runs in the terminal
// named terminalID, even though the session of that name may have ended.
//
// A binding is the evidence when there is one: the terminal is in use while a
// session bound to it is not terminated. Without one, the session of that name
// having been ended by /clear is the evidence, because its agent runs on with
// a new conversation. Hooks installed before the binding existed do not report
// the new session's terminal, so that reason is all they leave.
func (s *Store) TerminalInUse(terminalID string) (bool, error) {
	var inUse bool
	err := s.db.QueryRow(
		`SELECT EXISTS (SELECT 1 FROM sessions
		                 WHERE terminal_id = ? AND session_id != ? AND status != 'terminated')
		     OR (NOT EXISTS (SELECT 1 FROM sessions WHERE terminal_id = ? AND session_id != ?)
		         AND EXISTS (SELECT 1 FROM sessions
		                      WHERE session_id = ? AND status = 'terminated' AND last_event = ?))`,
		terminalID, terminalID, terminalID, terminalID, terminalID, ClearedEvent,
	).Scan(&inUse)
	if err != nil && err != sql.ErrNoRows {
		return false, fmt.Errorf("check terminal %s: %w", terminalID, err)
	}
	return inUse, nil
}
