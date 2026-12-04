package store

import (
	"github.com/3zzozi/waha-pool/internal/redact"

	"context"
	"database/sql"
	"errors"
	"time"
)

// Alert is a condition that needs the user's attention.
type Alert struct {
	Key        string // stable identity, e.g. "auth:gdrive-1"
	Severity   string // "info", "warning" or "critical"
	Title      string
	Message    string
	ProviderID string
	FirstAt    time.Time
	LastAt     time.Time
	NotifiedAt time.Time
	ResolvedAt time.Time
	Count      int
}

// Active reports whether the alert is unresolved.
func (a Alert) Active() bool { return a.ResolvedAt.IsZero() }

// RaiseAlert records (or refreshes) an alert and returns it. A resolved
// alert with the same key is reopened.
func (s *Store) RaiseAlert(a Alert) (Alert, error) {
	now := s.nowNs()
	err := s.tx(context.Background(), func(tx *sql.Tx) error {
		var resolved int64
		err := tx.QueryRow(`SELECT resolved_at FROM alerts WHERE key = ?`, a.Key).Scan(&resolved)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			_, err = tx.Exec(`INSERT INTO alerts (key, severity, title, message, provider_id, first_at, last_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
				a.Key, a.Severity, a.Title, a.Message, a.ProviderID, now, now)
		case err != nil:
		case resolved != 0:
			_, err = tx.Exec(`UPDATE alerts SET severity = ?, title = ?, message = ?, provider_id = ?, first_at = ?, last_at = ?,
				notified_at = 0, resolved_at = 0, count = count + 1 WHERE key = ?`, a.Severity, a.Title, a.Message, a.ProviderID, now, now, a.Key)
		default:
			_, err = tx.Exec(`UPDATE alerts SET severity = ?, title = ?, message = ?, last_at = ?, count = count + 1 WHERE key = ?`,
				a.Severity, a.Title, a.Message, now, a.Key)
		}
		return err
	})
	if err != nil {
		return Alert{}, err
	}
	got, _, err := s.alert(a.Key)
	return got, err
}

func scanAlert(sc interface{ Scan(...any) error }) (Alert, error) {
	var a Alert
	var first, last, notified, resolved int64
	err := sc.Scan(&a.Key, &a.Severity, &a.Title, &a.Message, &a.ProviderID, &first, &last, &notified, &resolved, &a.Count)
	a.FirstAt, a.LastAt, a.NotifiedAt, a.ResolvedAt = nsTime(first), nsTime(last), nsTime(notified), nsTime(resolved)
	return a, err
}

const alertCols = `key, severity, title, message, provider_id, first_at, last_at, notified_at, resolved_at, count`

func (s *Store) alert(key string) (Alert, bool, error) {
	a, err := scanAlert(s.db.QueryRow(`SELECT `+alertCols+` FROM alerts WHERE key = ?`, key))
	if errors.Is(err, sql.ErrNoRows) {
		return a, false, nil
	}
	return a, err == nil, err
}

// MarkNotified records that the user was notified about an alert.
func (s *Store) MarkNotified(key string) error {
	_, err := s.db.Exec(`UPDATE alerts SET notified_at = ? WHERE key = ?`, s.nowNs(), key)
	return err
}

// ResolveAlert marks an alert resolved. It reports whether it was active.
func (s *Store) ResolveAlert(key string) (bool, error) {
	res, err := s.db.Exec(`UPDATE alerts SET resolved_at = ? WHERE key = ? AND resolved_at = 0`, s.nowNs(), key)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// Alerts returns alerts, newest first; active only if activeOnly.
func (s *Store) Alerts(activeOnly bool, limit int) ([]Alert, error) {
	q := `SELECT ` + alertCols + ` FROM alerts`
	if activeOnly {
		q += ` WHERE resolved_at = 0`
	}
	q += ` ORDER BY last_at DESC LIMIT ?`
	rows, err := s.db.Query(q, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Alert
	for rows.Next() {
		a, err := scanAlert(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// JobRun is the persisted state of a scheduled job.
type JobRun struct {
	Name      string
	LastStart time.Time
	LastEnd   time.Time
	LastOK    bool
	LastError string
	NextAt    time.Time
}

// JobRun returns a job's state (zero value if it never ran).
func (s *Store) JobRun(name string) (JobRun, error) {
	j := JobRun{Name: name}
	var start, end, next int64
	var ok int
	err := s.db.QueryRow(`SELECT last_start, last_end, last_ok, last_error, next_at FROM job_runs WHERE name = ?`, name).
		Scan(&start, &end, &ok, &j.LastError, &next)
	if errors.Is(err, sql.ErrNoRows) {
		return j, nil
	}
	j.LastStart, j.LastEnd, j.NextAt, j.LastOK = nsTime(start), nsTime(end), nsTime(next), ok != 0
	return j, err
}

// SaveJobRun persists a job's state.
func (s *Store) SaveJobRun(j JobRun) error {
	_, err := s.db.Exec(`INSERT INTO job_runs (name, last_start, last_end, last_ok, last_error, next_at) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(name) DO UPDATE SET last_start = excluded.last_start, last_end = excluded.last_end,
		last_ok = excluded.last_ok, last_error = excluded.last_error, next_at = excluded.next_at`,
		j.Name, tNs(j.LastStart), tNs(j.LastEnd), b2i(j.LastOK), redact.String(j.LastError), tNs(j.NextAt))
	return err
}

// JobRuns returns every job's state.
func (s *Store) JobRuns() ([]JobRun, error) {
	rows, err := s.db.Query(`SELECT name, last_start, last_end, last_ok, last_error, next_at FROM job_runs ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []JobRun
	for rows.Next() {
		var j JobRun
		var start, end, next int64
		var ok int
		if err := rows.Scan(&j.Name, &start, &end, &ok, &j.LastError, &next); err != nil {
			return nil, err
		}
		j.LastStart, j.LastEnd, j.NextAt, j.LastOK = nsTime(start), nsTime(end), nsTime(next), ok != 0
		out = append(out, j)
	}
	return out, rows.Err()
}

// ConfirmLogin records that the user signed in to a provider's website (for
// providers whose inactivity rules count only interactive logins).
func (s *Store) ConfirmLogin(providerID string) error {
	_, err := s.db.Exec(`UPDATE providers SET login_confirmed_at = ? WHERE id = ?`, s.nowNs(), providerID)
	return err
}

// LoginConfirmedAt returns when the user last confirmed a web login.
func (s *Store) LoginConfirmedAt(providerID string) (time.Time, error) {
	var ns int64
	err := s.db.QueryRow(`SELECT login_confirmed_at FROM providers WHERE id = ?`, providerID).Scan(&ns)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, nil
	}
	return nsTime(ns), err
}
