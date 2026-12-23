package dynacat

import (
	"database/sql"
	"log/slog"
	"sync"
	"time"
)

// Signing out cancels a password session, so a copy of its cookie stops
// working too. Cancelled sessions are kept in memory (see revokeSessionToken)
// and, once persistTo has been given the database, in the revoked_sessions
// table, so restarting or updating DashDen doesn't bring one back. Only a hash
// of each session is written to disk.
type revokedSessionStore struct {
	mu   sync.Mutex
	path string
	db   *sql.DB
}

// Shared across config reloads, like revokedSessionTokens.
var revokedSessions = &revokedSessionStore{}

// persistTo loads the sessions cancelled earlier from the database at path and
// saves new ones there. Calling it again with the same path does nothing. If
// the database can't be used, they stay in memory only.
func (s *revokedSessionStore) persistTo(path string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if path == "" || s.path == path {
		return
	}

	db, err := openSQLite(path)
	if err == nil {
		_, err = db.Exec(`CREATE TABLE IF NOT EXISTS revoked_sessions (
			id_hash    TEXT    PRIMARY KEY,
			expires_at INTEGER NOT NULL
		)`)
	}
	if err == nil {
		err = loadRevokedSessions(db, time.Now())
	}
	if err != nil {
		if db != nil {
			db.Close()
		}
		slog.Error("Could not use the database for signed-out sessions, a copied sign-in cookie may work again after a restart", "path", path, "error", err)
		return
	}

	if s.db != nil {
		s.db.Close()
	}
	s.db, s.path = db, path
}

func loadRevokedSessions(db *sql.DB, now time.Time) error {
	rows, err := db.Query(`SELECT id_hash, expires_at FROM revoked_sessions WHERE expires_at > ?`, now.Unix())
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		var expires int64
		if err := rows.Scan(&key, &expires); err != nil {
			return err
		}
		revokedSessionTokens.Store(key, time.Unix(expires, 0))
	}
	return rows.Err()
}

func (s *revokedSessionStore) save(key string, expires, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return
	}
	_, err := s.db.Exec(`DELETE FROM revoked_sessions WHERE expires_at <= ?`, now.Unix())
	if err == nil {
		_, err = s.db.Exec(`INSERT OR REPLACE INTO revoked_sessions (id_hash, expires_at) VALUES (?, ?)`, key, expires.Unix())
	}
	if err != nil {
		slog.Error("Could not save a signed-out session", "error", err)
	}
}
