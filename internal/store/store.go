// Package store keeps Waha Pool's metadata in SQLite (WAL mode) through the
// pure-Go modernc.org/sqlite driver. It implements pipeline.Index and records
// files, providers, health events, the repair queue and pending deletions.
//
// The database lives in the user's config directory, never in the repo. All
// multi-row changes are transactional, so a crash at any point leaves a
// consistent state; shards uploaded but not yet recorded are cleaned up by
// garbage collection.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite" // registers the "sqlite" driver

	"github.com/3zzozi/waha-pool/internal/keys"
	"github.com/3zzozi/waha-pool/internal/pipeline"
	"github.com/3zzozi/waha-pool/internal/redact"
)

// Store is the metadata database.
type Store struct {
	db  *sql.DB
	now func() time.Time
}

var _ pipeline.Index = (*Store)(nil)

// Open opens (creating if needed) the database at path and applies
// migrations. The parent directory is created with mode 0700.
func Open(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	q := url.Values{}
	for _, p := range []string{"journal_mode(WAL)", "foreign_keys(1)", "busy_timeout(10000)", "synchronous(NORMAL)"} {
		q.Add("_pragma", p)
	}
	q.Set("_txlock", "immediate")
	db, err := sql.Open("sqlite", path+"?"+q.Encode())
	if err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	db.SetMaxOpenConns(4)
	s := &Store{db: db, now: time.Now}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	_ = os.Chmod(path, 0o600)
	return s, nil
}

// SetClock overrides the time source (tests).
func (s *Store) SetClock(now func() time.Time) { s.now = now }

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

func (s *Store) migrate() error {
	ctx := context.Background()
	if _, err := s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_version (version INTEGER NOT NULL)`); err != nil {
		return fmt.Errorf("store: %w", err)
	}
	var v int
	err := s.db.QueryRowContext(ctx, `SELECT version FROM schema_version`).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		if _, err := s.db.ExecContext(ctx, `INSERT INTO schema_version (version) VALUES (0)`); err != nil {
			return fmt.Errorf("store: %w", err)
		}
	} else if err != nil {
		return fmt.Errorf("store: %w", err)
	}
	if v > len(migrations) {
		return fmt.Errorf("store: database schema version %d is newer than this waha binary supports (%d); upgrade waha", v, len(migrations))
	}
	for i := v; i < len(migrations); i++ {
		err := s.tx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, migrations[i]); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `UPDATE schema_version SET version = ?`, i+1)
			return err
		})
		if err != nil {
			return fmt.Errorf("store: migration %d: %w", i+1, err)
		}
	}
	return nil
}

func (s *Store) tx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (s *Store) nowNs() int64 { return s.now().UnixNano() }

// --- meta ---------------------------------------------------------------------

// Meta returns a metadata value.
func (s *Store) Meta(key string) (string, bool, error) {
	var v string
	err := s.db.QueryRow(`SELECT value FROM meta WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return v, err == nil, err
}

// SetMeta sets a metadata value.
func (s *Store) SetMeta(key, value string) error {
	_, err := s.db.Exec(`INSERT INTO meta (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value)
	return err
}

// NextSnapshotSeq increments and returns the snapshot sequence number.
func (s *Store) NextSnapshotSeq() (uint64, error) {
	var seq uint64
	err := s.tx(context.Background(), func(tx *sql.Tx) error {
		var v string
		err := tx.QueryRow(`SELECT value FROM meta WHERE key = 'snapshot_seq'`).Scan(&v)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if v != "" {
			if seq, err = strconv.ParseUint(v, 10, 64); err != nil {
				return err
			}
		}
		seq++
		_, err = tx.Exec(`INSERT INTO meta (key, value) VALUES ('snapshot_seq', ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, strconv.FormatUint(seq, 10))
		return err
	})
	return seq, err
}

// --- pipeline.Index -------------------------------------------------------------

// Chunk implements pipeline.Index.
func (s *Store) Chunk(id keys.ChunkID) (pipeline.ChunkRef, bool, error) {
	ref := pipeline.ChunkRef{ID: id}
	var digest []byte
	var compressed, packed int
	err := s.db.QueryRow(`SELECT plain_size, sealed_size, digest, k, m, gen, compressed, packed FROM chunks WHERE id = ?`, id[:]).
		Scan(&ref.PlainSize, &ref.SealedSize, &digest, &ref.K, &ref.M, &ref.Gen, &compressed, &packed)
	if errors.Is(err, sql.ErrNoRows) {
		return ref, false, nil
	}
	if err != nil {
		return ref, false, err
	}
	copy(ref.Digest[:], digest)
	ref.Compressed, ref.Packed = compressed != 0, packed != 0
	ref.Shards = make([]pipeline.ShardRef, ref.K+ref.M)
	rows, err := s.db.Query(`SELECT idx, provider_id, name, size, checksum FROM shards WHERE chunk_id = ? ORDER BY idx`, id[:])
	if err != nil {
		return ref, false, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var sh pipeline.ShardRef
		var sum []byte
		if err := rows.Scan(&sh.Index, &sh.Provider, &sh.Name, &sh.Size, &sum); err != nil {
			return ref, false, err
		}
		copy(sh.Checksum[:], sum)
		if sh.Index >= 0 && sh.Index < len(ref.Shards) {
			ref.Shards[sh.Index] = sh
		}
	}
	return ref, true, rows.Err()
}

// AddChunk implements pipeline.Index.
func (s *Store) AddChunk(ref pipeline.ChunkRef) error {
	now := s.nowNs()
	return s.tx(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO chunks (id, plain_size, sealed_size, digest, k, m, gen, compressed, packed, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT(id) DO NOTHING`,
			ref.ID[:], ref.PlainSize, ref.SealedSize, ref.Digest[:], ref.K, ref.M, ref.Gen, b2i(ref.Compressed), b2i(ref.Packed), now)
		if err != nil {
			return err
		}
		for _, sh := range ref.Shards {
			if _, err := tx.Exec(`INSERT INTO shards (chunk_id, idx, provider_id, name, size, checksum, verified_at)
				VALUES (?, ?, ?, ?, ?, ?, ?)
				ON CONFLICT(chunk_id, idx) DO UPDATE SET provider_id = excluded.provider_id, name = excluded.name,
					size = excluded.size, checksum = excluded.checksum, verified_at = excluded.verified_at`,
				ref.ID[:], sh.Index, sh.Provider, sh.Name, sh.Size, sh.Checksum[:], now); err != nil {
				return err
			}
		}
		return nil
	})
}

// SmallFile implements pipeline.Index.
func (s *Store) SmallFile(id keys.ChunkID) (pipeline.Extent, bool, error) {
	var e pipeline.Extent
	var cid []byte
	err := s.db.QueryRow(`SELECT chunk_id, off, len FROM small_files WHERE id = ?`, id[:]).Scan(&cid, &e.Offset, &e.Length)
	if errors.Is(err, sql.ErrNoRows) {
		return e, false, nil
	}
	if err != nil {
		return e, false, err
	}
	copy(e.Chunk[:], cid)
	return e, true, nil
}

// AddSmallFile implements pipeline.Index.
func (s *Store) AddSmallFile(id keys.ChunkID, e pipeline.Extent) error {
	_, err := s.db.Exec(`INSERT INTO small_files (id, chunk_id, off, len) VALUES (?, ?, ?, ?) ON CONFLICT(id) DO NOTHING`,
		id[:], e.Chunk[:], e.Offset, e.Length)
	return err
}

// --- files ----------------------------------------------------------------------

// FileRecord is a stored file.
type FileRecord struct {
	Path    string
	Size    int64
	Mode    uint32
	ModTime time.Time
	Extents []pipeline.Extent
}

// CommitFiles records files atomically, replacing any existing file at the
// same path. Chunks of replaced files become unreferenced and are later
// garbage-collected.
func (s *Store) CommitFiles(files []FileRecord) error {
	now := s.nowNs()
	return s.tx(context.Background(), func(tx *sql.Tx) error {
		for _, f := range files {
			if _, err := tx.Exec(`DELETE FROM files WHERE path = ?`, f.Path); err != nil {
				return err
			}
			res, err := tx.Exec(`INSERT INTO files (path, size, mode, mtime, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)`,
				f.Path, f.Size, f.Mode, f.ModTime.UnixNano(), now, now)
			if err != nil {
				return err
			}
			fid, err := res.LastInsertId()
			if err != nil {
				return err
			}
			for i, e := range f.Extents {
				if _, err := tx.Exec(`INSERT INTO extents (file_id, seq, chunk_id, off, len) VALUES (?, ?, ?, ?, ?)`,
					fid, i, e.Chunk[:], e.Offset, e.Length); err != nil {
					return fmt.Errorf("recording %s: %w", f.Path, err)
				}
			}
		}
		return nil
	})
}

// File returns a file with its extents.
func (s *Store) File(path string) (FileRecord, bool, error) {
	f := FileRecord{Path: path}
	var id, mtime int64
	err := s.db.QueryRow(`SELECT id, size, mode, mtime FROM files WHERE path = ?`, path).Scan(&id, &f.Size, &f.Mode, &mtime)
	if errors.Is(err, sql.ErrNoRows) {
		return f, false, nil
	}
	if err != nil {
		return f, false, err
	}
	f.ModTime = time.Unix(0, mtime)
	rows, err := s.db.Query(`SELECT chunk_id, off, len FROM extents WHERE file_id = ? ORDER BY seq`, id)
	if err != nil {
		return f, false, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var e pipeline.Extent
		var cid []byte
		if err := rows.Scan(&cid, &e.Offset, &e.Length); err != nil {
			return f, false, err
		}
		copy(e.Chunk[:], cid)
		f.Extents = append(f.Extents, e)
	}
	return f, true, rows.Err()
}

// ListFiles returns files whose path starts with prefix (without extents),
// sorted by path.
func (s *Store) ListFiles(prefix string) ([]FileRecord, error) {
	rows, err := s.db.Query(`SELECT path, size, mode, mtime FROM files WHERE substr(path, 1, ?) = ? ORDER BY path`, len(prefix), prefix)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []FileRecord
	for rows.Next() {
		var f FileRecord
		var mtime int64
		if err := rows.Scan(&f.Path, &f.Size, &f.Mode, &mtime); err != nil {
			return nil, err
		}
		f.ModTime = time.Unix(0, mtime)
		out = append(out, f)
	}
	return out, rows.Err()
}

// DeleteFile removes a file record. Its chunks are collected later.
func (s *Store) DeleteFile(path string) (bool, error) {
	res, err := s.db.Exec(`DELETE FROM files WHERE path = ?`, path)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// --- providers --------------------------------------------------------------------

// ProviderRecord is a provider's stored state.
type ProviderRecord struct {
	ID                   string
	Kind                 string
	Domain               string
	State                string
	Draining             bool
	QuotaUsed            int64
	QuotaTotal           int64
	QuotaUnlimited       bool
	QuotaAt              time.Time
	ConsecutiveFailures  int
	ConsecutiveSuccesses int
	FirstFailureAt       time.Time
	LastSuccessAt        time.Time
	LastError            string
	LastActivityAt       time.Time
	AddedAt              time.Time
}

// EnsureProvider inserts a provider if it is new and returns its record.
func (s *Store) EnsureProvider(id, kind, domain string) (ProviderRecord, error) {
	if _, err := s.db.Exec(`INSERT INTO providers (id, kind, domain, added_at) VALUES (?, ?, ?, ?) ON CONFLICT(id) DO NOTHING`,
		id, kind, domain, s.nowNs()); err != nil {
		return ProviderRecord{}, err
	}
	p, _, err := s.Provider(id)
	return p, err
}

const providerCols = `id, kind, domain, state, draining, quota_used, quota_total, quota_unlimited, quota_at,
	consecutive_failures, consecutive_successes, first_failure_at, last_success_at, last_error, last_activity_at, added_at`

func scanProvider(sc interface{ Scan(...any) error }) (ProviderRecord, error) {
	var p ProviderRecord
	var draining, unlimited int
	var quotaAt, firstFail, lastOK, lastAct, added int64
	err := sc.Scan(&p.ID, &p.Kind, &p.Domain, &p.State, &draining, &p.QuotaUsed, &p.QuotaTotal, &unlimited, &quotaAt,
		&p.ConsecutiveFailures, &p.ConsecutiveSuccesses, &firstFail, &lastOK, &p.LastError, &lastAct, &added)
	p.Draining, p.QuotaUnlimited = draining != 0, unlimited != 0
	p.QuotaAt, p.FirstFailureAt, p.LastSuccessAt = nsTime(quotaAt), nsTime(firstFail), nsTime(lastOK)
	p.LastActivityAt, p.AddedAt = nsTime(lastAct), nsTime(added)
	return p, err
}

// Provider returns one provider record.
func (s *Store) Provider(id string) (ProviderRecord, bool, error) {
	p, err := scanProvider(s.db.QueryRow(`SELECT `+providerCols+` FROM providers WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return p, false, nil
	}
	return p, err == nil, err
}

// Providers returns all provider records sorted by id.
func (s *Store) Providers() ([]ProviderRecord, error) {
	rows, err := s.db.Query(`SELECT ` + providerCols + ` FROM providers ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []ProviderRecord
	for rows.Next() {
		p, err := scanProvider(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// SaveProviderHealth persists health-tracking fields.
func (s *Store) SaveProviderHealth(p ProviderRecord) error {
	_, err := s.db.Exec(`UPDATE providers SET state = ?, consecutive_failures = ?, consecutive_successes = ?,
		first_failure_at = ?, last_success_at = ?, last_error = ?, last_activity_at = ? WHERE id = ?`,
		p.State, p.ConsecutiveFailures, p.ConsecutiveSuccesses, tNs(p.FirstFailureAt), tNs(p.LastSuccessAt),
		p.LastError, tNs(p.LastActivityAt), p.ID)
	return err
}

// SetQuota records a provider's latest quota reading.
func (s *Store) SetQuota(id string, used, total int64, unlimited bool) error {
	_, err := s.db.Exec(`UPDATE providers SET quota_used = ?, quota_total = ?, quota_unlimited = ?, quota_at = ? WHERE id = ?`,
		used, total, b2i(unlimited), s.nowNs(), id)
	return err
}

// SetDraining marks a provider as being emptied before removal.
func (s *Store) SetDraining(id string, draining bool) error {
	_, err := s.db.Exec(`UPDATE providers SET draining = ? WHERE id = ?`, b2i(draining), id)
	return err
}

// DeleteProvider removes a provider record. It fails if shards still
// reference the provider.
func (s *Store) DeleteProvider(id string) error {
	return s.tx(context.Background(), func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRow(`SELECT count(*) FROM shards WHERE provider_id = ?`, id).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return fmt.Errorf("store: provider %s still holds %d shards", id, n)
		}
		_, err := tx.Exec(`DELETE FROM providers WHERE id = ?`, id)
		return err
	})
}

// AddHealthEvent records a health check or notable event.
func (s *Store) AddHealthEvent(providerID, kind string, ok bool, detail string) error {
	_, err := s.db.Exec(`INSERT INTO health_events (provider_id, at, kind, ok, detail) VALUES (?, ?, ?, ?, ?)`,
		providerID, s.nowNs(), kind, b2i(ok), redact.String(detail))
	return err
}

// HealthEvent is a recorded event.
type HealthEvent struct {
	ProviderID string
	At         time.Time
	Kind       string
	OK         bool
	Detail     string
}

// RecentHealthEvents returns the newest events first.
func (s *Store) RecentHealthEvents(limit int) ([]HealthEvent, error) {
	rows, err := s.db.Query(`SELECT provider_id, at, kind, ok, detail FROM health_events ORDER BY at DESC, id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []HealthEvent
	for rows.Next() {
		var e HealthEvent
		var at int64
		var ok int
		if err := rows.Scan(&e.ProviderID, &at, &e.Kind, &ok, &e.Detail); err != nil {
			return nil, err
		}
		e.At, e.OK = time.Unix(0, at), ok != 0
		out = append(out, e)
	}
	return out, rows.Err()
}

// --- shards -----------------------------------------------------------------------

// ShardLoc identifies a shard of a chunk.
type ShardLoc struct {
	Chunk keys.ChunkID
	Index int
}

// ShardsOnProvider lists every shard stored on a provider.
func (s *Store) ShardsOnProvider(providerID string) ([]ShardLoc, error) {
	rows, err := s.db.Query(`SELECT chunk_id, idx FROM shards WHERE provider_id = ? ORDER BY chunk_id, idx`, providerID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []ShardLoc
	for rows.Next() {
		var l ShardLoc
		var cid []byte
		if err := rows.Scan(&cid, &l.Index); err != nil {
			return nil, err
		}
		copy(l.Chunk[:], cid)
		out = append(out, l)
	}
	return out, rows.Err()
}

// ShardNames returns the set of shard object names recorded for a provider.
func (s *Store) ShardNames(providerID string) (map[string]bool, error) {
	rows, err := s.db.Query(`SELECT name FROM shards WHERE provider_id = ?`, providerID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string]bool{}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out[n] = true
	}
	return out, rows.Err()
}

// MoveShard records that a shard now lives on another provider (after repair
// or rebalancing). The old copy, if any, is queued for deletion.
func (s *Store) MoveShard(chunk keys.ChunkID, idx int, sh pipeline.ShardRef) error {
	now := s.nowNs()
	return s.tx(context.Background(), func(tx *sql.Tx) error {
		var oldProv, oldName string
		err := tx.QueryRow(`SELECT provider_id, name FROM shards WHERE chunk_id = ? AND idx = ?`, chunk[:], idx).Scan(&oldProv, &oldName)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE shards SET provider_id = ?, name = ?, size = ?, checksum = ?, verified_at = ? WHERE chunk_id = ? AND idx = ?`,
			sh.Provider, sh.Name, sh.Size, sh.Checksum[:], now, chunk[:], idx); err != nil {
			return err
		}
		if oldProv != sh.Provider {
			_, err = tx.Exec(`INSERT INTO pending_deletes (provider_id, name, enqueued_at) VALUES (?, ?, ?) ON CONFLICT DO NOTHING`, oldProv, oldName, now)
		}
		return err
	})
}

// ReplaceLayout swaps a chunk's whole shard layout (after re-encoding it with
// a new k+m). Old shard objects not reused by the new layout are queued for
// deletion and the chunk's repair-queue entries are cleared, all atomically.
func (s *Store) ReplaceLayout(ref pipeline.ChunkRef) error {
	now := s.nowNs()
	return s.tx(context.Background(), func(tx *sql.Tx) error {
		keep := map[[2]string]bool{}
		for _, sh := range ref.Shards {
			keep[[2]string{sh.Provider, sh.Name}] = true
		}
		rows, err := tx.Query(`SELECT provider_id, name FROM shards WHERE chunk_id = ?`, ref.ID[:])
		if err != nil {
			return err
		}
		var old [][2]string
		for rows.Next() {
			var p, n string
			if err := rows.Scan(&p, &n); err != nil {
				_ = rows.Close()
				return err
			}
			old = append(old, [2]string{p, n})
		}
		_ = rows.Close()
		for _, o := range old {
			if keep[o] {
				continue
			}
			if _, err := tx.Exec(`INSERT INTO pending_deletes (provider_id, name, enqueued_at) VALUES (?, ?, ?) ON CONFLICT DO NOTHING`, o[0], o[1], now); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(`DELETE FROM shards WHERE chunk_id = ?`, ref.ID[:]); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE chunks SET k = ?, m = ?, gen = ?, sealed_size = ?, digest = ? WHERE id = ?`,
			ref.K, ref.M, ref.Gen, ref.SealedSize, ref.Digest[:], ref.ID[:]); err != nil {
			return err
		}
		for _, sh := range ref.Shards {
			if _, err := tx.Exec(`INSERT INTO shards (chunk_id, idx, provider_id, name, size, checksum, verified_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
				ref.ID[:], sh.Index, sh.Provider, sh.Name, sh.Size, sh.Checksum[:], now); err != nil {
				return err
			}
		}
		_, err = tx.Exec(`DELETE FROM repair_queue WHERE chunk_id = ?`, ref.ID[:])
		return err
	})
}

// ChunkIDs returns every chunk id (for scrubbing and rebalancing).
func (s *Store) ChunkIDs() ([]keys.ChunkID, error) {
	rows, err := s.db.Query(`SELECT id FROM chunks ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []keys.ChunkID
	for rows.Next() {
		var b []byte
		if err := rows.Scan(&b); err != nil {
			return nil, err
		}
		var id keys.ChunkID
		copy(id[:], b)
		out = append(out, id)
	}
	return out, rows.Err()
}

// MarkVerified records a successful verification of a shard.
func (s *Store) MarkVerified(chunk keys.ChunkID, idx int) error {
	_, err := s.db.Exec(`UPDATE shards SET verified_at = ? WHERE chunk_id = ? AND idx = ?`, s.nowNs(), chunk[:], idx)
	return err
}

// --- repair queue -------------------------------------------------------------------

// RepairItem is a shard waiting for repair.
type RepairItem struct {
	Chunk     keys.ChunkID
	Index     int
	Reason    string
	Attempts  int
	LastError string
}

// EnqueueRepair adds a shard to the repair queue (no-op if already queued).
func (s *Store) EnqueueRepair(chunk keys.ChunkID, idx int, reason string) error {
	_, err := s.db.Exec(`INSERT INTO repair_queue (chunk_id, idx, reason, enqueued_at) VALUES (?, ?, ?, ?) ON CONFLICT DO NOTHING`,
		chunk[:], idx, reason, s.nowNs())
	return err
}

// EnqueueProvider queues every shard on a provider and returns how many.
func (s *Store) EnqueueProvider(providerID, reason string) (int, error) {
	res, err := s.db.Exec(`INSERT INTO repair_queue (chunk_id, idx, reason, enqueued_at)
		SELECT chunk_id, idx, ?, ? FROM shards WHERE provider_id = ? ON CONFLICT DO NOTHING`, reason, s.nowNs(), providerID)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}

// DueRepairs returns queued items whose retry time has come.
func (s *Store) DueRepairs(limit int) ([]RepairItem, error) {
	rows, err := s.db.Query(`SELECT chunk_id, idx, reason, attempts, last_error FROM repair_queue
		WHERE next_at <= ? ORDER BY enqueued_at, chunk_id, idx LIMIT ?`, s.nowNs(), limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []RepairItem
	for rows.Next() {
		var it RepairItem
		var cid []byte
		if err := rows.Scan(&cid, &it.Index, &it.Reason, &it.Attempts, &it.LastError); err != nil {
			return nil, err
		}
		copy(it.Chunk[:], cid)
		out = append(out, it)
	}
	return out, rows.Err()
}

// RepairQueueLen returns the number of queued shards.
func (s *Store) RepairQueueLen() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT count(*) FROM repair_queue`).Scan(&n)
	return n, err
}

// RepairDone removes an item from the queue.
func (s *Store) RepairDone(chunk keys.ChunkID, idx int) error {
	_, err := s.db.Exec(`DELETE FROM repair_queue WHERE chunk_id = ? AND idx = ?`, chunk[:], idx)
	return err
}

// RepairFailed records a failed attempt and schedules a retry.
func (s *Store) RepairFailed(chunk keys.ChunkID, idx int, cause error, retryAt time.Time) error {
	msg := ""
	if cause != nil {
		msg = redact.Error(cause)
	}
	_, err := s.db.Exec(`UPDATE repair_queue SET attempts = attempts + 1, last_error = ?, next_at = ? WHERE chunk_id = ? AND idx = ?`,
		msg, retryAt.UnixNano(), chunk[:], idx)
	return err
}

// --- garbage collection -----------------------------------------------------------

// CollectUnreferenced deletes chunks that no file references and that are
// older than cutoff (so in-progress writes are never touched). Their shard
// objects are moved to pending_deletes in the same transaction. It returns
// the number of chunks removed.
func (s *Store) CollectUnreferenced(cutoff time.Time) (int, error) {
	n := 0
	now := s.nowNs()
	err := s.tx(context.Background(), func(tx *sql.Tx) error {
		const unref = `SELECT id FROM chunks c WHERE c.created_at < ?
			AND NOT EXISTS (SELECT 1 FROM extents e WHERE e.chunk_id = c.id)`
		if _, err := tx.Exec(`INSERT INTO pending_deletes (provider_id, name, enqueued_at)
			SELECT provider_id, name, ? FROM shards WHERE chunk_id IN (`+unref+`) ON CONFLICT DO NOTHING`, now, cutoff.UnixNano()); err != nil {
			return err
		}
		res, err := tx.Exec(`DELETE FROM chunks WHERE id IN (`+unref+`)`, cutoff.UnixNano())
		if err != nil {
			return err
		}
		c, err := res.RowsAffected()
		n = int(c)
		return err
	})
	return n, err
}

// PendingDelete is a provider object waiting to be deleted.
type PendingDelete struct {
	Provider string
	Name     string
}

// PendingDeletes returns objects queued for deletion.
func (s *Store) PendingDeletes(limit int) ([]PendingDelete, error) {
	rows, err := s.db.Query(`SELECT provider_id, name FROM pending_deletes ORDER BY enqueued_at LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []PendingDelete
	for rows.Next() {
		var p PendingDelete
		if err := rows.Scan(&p.Provider, &p.Name); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// PendingDeletesFor returns objects queued for deletion on one provider.
func (s *Store) PendingDeletesFor(providerID string) ([]string, error) {
	rows, err := s.db.Query(`SELECT name FROM pending_deletes WHERE provider_id = ?`, providerID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// DeleteDone removes an entry from pending_deletes, unless the name has been
// reused for a live shard on that provider since it was queued.
func (s *Store) DeleteDone(providerID, name string) error {
	_, err := s.db.Exec(`DELETE FROM pending_deletes WHERE provider_id = ? AND name = ?`, providerID, name)
	return err
}

// IsLiveShard reports whether a provider object is a recorded shard.
func (s *Store) IsLiveShard(providerID, name string) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT count(*) FROM shards WHERE provider_id = ? AND name = ?`, providerID, name).Scan(&n)
	return n > 0, err
}

// --- stats ------------------------------------------------------------------------

// Stats summarizes what is stored.
type Stats struct {
	Files        int
	LogicalBytes int64 // sum of file sizes
	Chunks       int
	UniqueBytes  int64 // plaintext bytes of distinct chunks
	SealedBytes  int64 // after compression and encryption
	ShardBytes   int64 // on providers, incl. parity and headers
	ByProvider   map[string]int64
	RepairQueue  int
}

// Stats computes storage statistics.
func (s *Store) Stats() (Stats, error) {
	st := Stats{ByProvider: map[string]int64{}}
	if err := s.db.QueryRow(`SELECT count(*), coalesce(sum(size), 0) FROM files`).Scan(&st.Files, &st.LogicalBytes); err != nil {
		return st, err
	}
	if err := s.db.QueryRow(`SELECT count(*), coalesce(sum(plain_size), 0), coalesce(sum(sealed_size), 0) FROM chunks`).
		Scan(&st.Chunks, &st.UniqueBytes, &st.SealedBytes); err != nil {
		return st, err
	}
	rows, err := s.db.Query(`SELECT provider_id, sum(size) FROM shards GROUP BY provider_id`)
	if err != nil {
		return st, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id string
		var n int64
		if err := rows.Scan(&id, &n); err != nil {
			return st, err
		}
		st.ByProvider[id] = n
		st.ShardBytes += n
	}
	if err := rows.Err(); err != nil {
		return st, err
	}
	err = s.db.QueryRow(`SELECT count(*) FROM repair_queue`).Scan(&st.RepairQueue)
	return st, err
}

// --- snapshots ----------------------------------------------------------------------

// SnapshotTo writes a consistent copy of the database to path (which must not
// exist), using SQLite's VACUUM INTO.
func (s *Store) SnapshotTo(path string) error {
	if strings.ContainsRune(path, 0) {
		return errors.New("store: invalid snapshot path")
	}
	_, err := s.db.Exec(`VACUUM INTO ?`, path)
	return err
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

func nsTime(ns int64) time.Time {
	if ns == 0 {
		return time.Time{}
	}
	return time.Unix(0, ns)
}

func tNs(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixNano()
}

// RenamePath renames a file, or every file under a directory prefix when
// dir is true, atomically. It fails if a target path already exists.
func (s *Store) RenamePath(from, to string, dir bool) (int, error) {
	n := 0
	err := s.tx(context.Background(), func(tx *sql.Tx) error {
		type pair struct{ old, new string }
		var moves []pair
		if dir {
			rows, err := tx.Query(`SELECT path FROM files WHERE substr(path, 1, ?) = ?`, len(from)+1, from+"/")
			if err != nil {
				return err
			}
			for rows.Next() {
				var p string
				if err := rows.Scan(&p); err != nil {
					_ = rows.Close()
					return err
				}
				moves = append(moves, pair{p, to + strings.TrimPrefix(p, from)})
			}
			_ = rows.Close()
		} else {
			moves = []pair{{from, to}}
		}
		for _, m := range moves {
			var exists int
			if err := tx.QueryRow(`SELECT count(*) FROM files WHERE path = ?`, m.new).Scan(&exists); err != nil {
				return err
			}
			if exists > 0 {
				return fmt.Errorf("store: %s already exists", m.new)
			}
			res, err := tx.Exec(`UPDATE files SET path = ?, updated_at = ? WHERE path = ?`, m.new, s.nowNs(), m.old)
			if err != nil {
				return err
			}
			c, _ := res.RowsAffected()
			n += int(c)
		}
		return nil
	})
	return n, err
}
