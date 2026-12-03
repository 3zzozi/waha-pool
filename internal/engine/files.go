package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/3zzozi/waha-pool/internal/pipeline"
	"github.com/3zzozi/waha-pool/internal/store"
)

// FileInfo describes a stored file.
type FileInfo struct {
	Path    string
	Size    int64
	Mode    fs.FileMode
	ModTime time.Time
}

// PutItem is one file to store. Open may be called more than once if the
// write has to be retried (e.g. a provider failed mid-upload).
type PutItem struct {
	Path    string
	Open    func() (io.ReadCloser, error)
	Mode    fs.FileMode
	ModTime time.Time
}

// CleanPath normalizes a pool path: forward slashes, a leading "/", no "."
// or ".." elements, valid UTF-8, no control characters.
func CleanPath(p string) (string, error) {
	if !utf8.ValidString(p) || strings.ContainsFunc(p, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return "", fmt.Errorf("invalid path %q", p)
	}
	for _, part := range strings.Split(strings.ReplaceAll(p, `\`, "/"), "/") {
		if part == ".." {
			return "", fmt.Errorf("invalid path %q: '..' is not allowed", p)
		}
	}
	c := path.Clean("/" + strings.ReplaceAll(p, `\`, "/"))
	if c == "/" {
		return "", fmt.Errorf("invalid path %q: a file name is required", p)
	}
	return c, nil
}

// PutBatch stores files in one session (small files are packed together) and
// records them atomically: either every file in the batch is committed or
// none is. If providers fail mid-write, the engine re-plans around them and
// retries; chunks that were already uploaded are reused.
func (e *Engine) PutBatch(ctx context.Context, items []PutItem) (pipeline.Stats, error) {
	for i := range items {
		c, err := CleanPath(items[i].Path)
		if err != nil {
			return pipeline.Stats{}, err
		}
		items[i].Path = c
	}
	var stats pipeline.Stats
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		stats, err = e.putOnce(ctx, items)
		if err == nil || !errors.Is(err, pipeline.ErrNoPlacement) || ctx.Err() != nil {
			break
		}
		// A provider failed during the write: it is now blocked for new
		// shards, so re-plan the layout and try again.
		e.markDirty()
	}
	if err != nil {
		return stats, err
	}
	return stats, e.afterWrite(ctx)
}

func (e *Engine) putOnce(ctx context.Context, items []PutItem) (pipeline.Stats, error) {
	pool, err := e.currentPool()
	if err != nil {
		return pipeline.Stats{}, err
	}
	w := pool.NewWriter(ctx)
	records := make([]store.FileRecord, 0, len(items))
	files := make([]*pipeline.File, 0, len(items))
	for _, it := range items {
		rc, err := it.Open()
		if err != nil {
			_ = w.Close()
			return w.Stats(), fmt.Errorf("opening %s: %w", it.Path, err)
		}
		f, err := w.Add(it.Path, rc)
		_ = rc.Close()
		if err != nil {
			_ = w.Close()
			return w.Stats(), err
		}
		files = append(files, f)
	}
	if err := w.Close(); err != nil {
		return w.Stats(), err
	}
	for i, it := range items {
		mode := it.Mode
		if mode == 0 {
			mode = 0o644
		}
		mt := it.ModTime
		if mt.IsZero() {
			mt = e.opts.Clock()
		}
		records = append(records, store.FileRecord{Path: it.Path, Size: files[i].Size, Mode: uint32(mode.Perm()), ModTime: mt, Extents: files[i].Extents})
	}
	return w.Stats(), e.store.CommitFiles(records)
}

// Put stores one file from a reader. If r is not seekable the write cannot
// be retried after a provider failure; prefer PutBatch with Open for files.
func (e *Engine) Put(ctx context.Context, p string, r io.Reader, modTime time.Time) (pipeline.Stats, error) {
	var start int64
	seeker, ok := r.(io.Seeker)
	if ok {
		start, _ = seeker.Seek(0, io.SeekCurrent)
	}
	used := false
	open := func() (io.ReadCloser, error) {
		if used {
			if !ok {
				return nil, errors.New("cannot retry: the input cannot be read twice")
			}
			if _, err := seeker.Seek(start, io.SeekStart); err != nil {
				return nil, err
			}
		}
		used = true
		return io.NopCloser(r), nil
	}
	return e.PutBatch(ctx, []PutItem{{Path: p, Open: open, ModTime: modTime}})
}

// PutBytes is a convenience for small in-memory files.
func (e *Engine) PutBytes(ctx context.Context, p string, data []byte) (pipeline.Stats, error) {
	return e.Put(ctx, p, bytes.NewReader(data), time.Time{})
}

// Get writes a file's content to w. Damaged shards found while reading are
// queued for repair automatically.
func (e *Engine) Get(ctx context.Context, p string, w io.Writer) error {
	c, err := CleanPath(p)
	if err != nil {
		return err
	}
	rec, ok, err := e.store.File(c)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%s: %w", c, fs.ErrNotExist)
	}
	pool, err := e.currentPool()
	if err != nil {
		return err
	}
	_, err = pool.ReadFile(ctx, &pipeline.File{Name: c, Size: rec.Size, Extents: rec.Extents}, w)
	return err
}

// Stat returns a file's metadata.
func (e *Engine) Stat(p string) (FileInfo, error) {
	c, err := CleanPath(p)
	if err != nil {
		return FileInfo{}, err
	}
	rec, ok, err := e.store.File(c)
	if err != nil {
		return FileInfo{}, err
	}
	if !ok {
		return FileInfo{}, fmt.Errorf("%s: %w", c, fs.ErrNotExist)
	}
	return FileInfo{Path: rec.Path, Size: rec.Size, Mode: fs.FileMode(rec.Mode), ModTime: rec.ModTime}, nil
}

// List returns files under a directory prefix ("/" for everything).
func (e *Engine) List(dir string) ([]FileInfo, error) {
	prefix := "/"
	if dir != "" && dir != "/" {
		c, err := CleanPath(dir)
		if err != nil {
			return nil, err
		}
		prefix = c + "/"
	}
	recs, err := e.store.ListFiles(prefix)
	if err != nil {
		return nil, err
	}
	out := make([]FileInfo, len(recs))
	for i, r := range recs {
		out[i] = FileInfo{Path: r.Path, Size: r.Size, Mode: fs.FileMode(r.Mode), ModTime: r.ModTime}
	}
	return out, nil
}

// Remove deletes a file. Its space is reclaimed by the next garbage
// collection (after the grace period), so a mistaken delete can still be
// undone by recovering an earlier snapshot until then.
func (e *Engine) Remove(ctx context.Context, p string) error {
	c, err := CleanPath(p)
	if err != nil {
		return err
	}
	ok, err := e.store.DeleteFile(c)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%s: %w", c, fs.ErrNotExist)
	}
	return e.afterWrite(ctx)
}

// afterWrite snapshots the metadata so a fresh machine can recover it.
func (e *Engine) afterWrite(ctx context.Context) error {
	if _, err := e.Snapshot(ctx); err != nil {
		return fmt.Errorf("files were saved, but backing up the file list to providers failed (will retry): %w", err)
	}
	return nil
}

// Rename moves a file, or a whole directory (every file under it).
func (e *Engine) Rename(ctx context.Context, from, to string) (int, error) {
	f, err := CleanPath(from)
	if err != nil {
		return 0, err
	}
	t, err := CleanPath(to)
	if err != nil {
		return 0, err
	}
	if t == f || strings.HasPrefix(t, f+"/") {
		return 0, fmt.Errorf("cannot move %s into itself", f)
	}
	_, isFile, err := e.store.File(f)
	if err != nil {
		return 0, err
	}
	n, err := e.store.RenamePath(f, t, !isFile)
	if err != nil {
		return n, err
	}
	if n == 0 {
		return 0, fmt.Errorf("%s: %w", f, fs.ErrNotExist)
	}
	return n, e.afterWrite(ctx)
}
