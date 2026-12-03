package pipeline

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sync"

	"golang.org/x/sync/errgroup"

	"github.com/3zzozi/waha-pool/internal/chunker"
	"github.com/3zzozi/waha-pool/internal/compress"
	"github.com/3zzozi/waha-pool/internal/keys"
)

// Writer adds files to the pool. Add is not safe for concurrent use; chunks
// are processed and uploaded concurrently in the background.
//
// File results are complete only after Close returns nil. If Close returns an
// error, none of the files written by this Writer should be recorded.
type Writer struct {
	p    *Pool
	g    *errgroup.Group
	gctx context.Context

	mu       sync.Mutex
	inflight map[keys.ChunkID][]func() error // callbacks run once the chunk is committed
	stats    Stats

	pack     []byte
	packed   []packEntry
	packByID map[keys.ChunkID]int64 // small-file id → offset in the current pack
	closed   bool
	err      error // sticky: the first failure of this session
}

type packEntry struct {
	file    *File
	smallID keys.ChunkID
	offset  int64
	length  int64
	dup     bool // duplicate of an earlier entry in the same pack
}

// NewWriter starts a write session.
func (p *Pool) NewWriter(ctx context.Context) *Writer {
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(p.cfg.Concurrency)
	return &Writer{
		p: p, g: g, gctx: gctx,
		inflight: map[keys.ChunkID][]func() error{},
		packByID: map[keys.ChunkID]int64{},
	}
}

// Add reads a file from r and schedules its chunks for upload.
func (w *Writer) Add(name string, r io.Reader) (*File, error) {
	if w.closed {
		if w.err != nil {
			return nil, w.err
		}
		return nil, errors.New("pipeline: writer is closed")
	}
	if err := w.gctx.Err(); err != nil {
		return nil, w.firstError(err)
	}
	f := &File{Name: name}

	// Read just enough to tell small files from large ones.
	limit := int64(w.p.cfg.PackThreshold)
	head, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", name, err)
	}
	w.mu.Lock()
	w.stats.Files++
	w.mu.Unlock()
	if int64(len(head)) <= limit {
		return f, w.addSmall(f, head)
	}
	return f, w.addLarge(f, io.MultiReader(bytes.NewReader(head), r))
}

func (w *Writer) addSmall(f *File, data []byte) error {
	f.Size = int64(len(data))
	w.mu.Lock()
	w.stats.SmallFiles++
	w.stats.BytesIn += f.Size
	w.mu.Unlock()
	if len(data) == 0 {
		return nil
	}
	sid := w.p.keys.SmallFileID(data)
	if ext, ok, err := w.p.idx.SmallFile(sid); err != nil {
		return err
	} else if ok {
		f.Extents = []Extent{ext}
		w.mu.Lock()
		w.stats.SmallFilesDeduped++
		w.mu.Unlock()
		return nil
	}
	f.Extents = []Extent{{}} // filled in when the pack is flushed
	if off, ok := w.packByID[sid]; ok {
		w.packed = append(w.packed, packEntry{file: f, smallID: sid, offset: off, length: f.Size, dup: true})
		w.mu.Lock()
		w.stats.SmallFilesDeduped++
		w.mu.Unlock()
		return nil
	}
	off := int64(len(w.pack))
	w.pack = append(w.pack, data...)
	w.packByID[sid] = off
	w.packed = append(w.packed, packEntry{file: f, smallID: sid, offset: off, length: f.Size})
	if len(w.pack) >= w.p.cfg.PackTarget {
		return w.flushPack()
	}
	return nil
}

func (w *Writer) addLarge(f *File, r io.Reader) error {
	s, err := chunker.NewSplitter(r, w.p.pol, w.p.cfg.Chunking)
	if err != nil {
		return err
	}
	hint := f.Name
	for {
		data, err := s.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("reading %s: %w", f.Name, err)
		}
		if err := w.gctx.Err(); err != nil {
			return w.firstError(err)
		}
		data = bytes.Clone(data) // the splitter reuses its buffer
		id := w.p.keys.ChunkID(data)
		f.Extents = append(f.Extents, Extent{Chunk: id, Length: int64(len(data))})
		f.Size += int64(len(data))
		w.mu.Lock()
		w.stats.BytesIn += int64(len(data))
		w.mu.Unlock()
		if err := w.submit(id, data, hint, false, nil); err != nil {
			return err
		}
	}
}

// flushPack turns the current pack into a chunk.
func (w *Writer) flushPack() error {
	if len(w.pack) == 0 {
		return nil
	}
	data := w.pack
	entries := w.packed
	w.pack, w.packed = nil, nil
	w.packByID = map[keys.ChunkID]int64{}

	id := w.p.keys.ChunkID(data)
	for _, e := range entries {
		e.file.Extents[0] = Extent{Chunk: id, Offset: e.offset, Length: e.length}
	}
	onCommit := func() error {
		for _, e := range entries {
			if e.dup {
				continue
			}
			if err := w.p.idx.AddSmallFile(e.smallID, Extent{Chunk: id, Offset: e.offset, Length: e.length}); err != nil {
				return err
			}
		}
		return nil
	}
	return w.submit(id, data, "", true, onCommit)
}

// submit schedules a chunk for storage unless it already exists or is in
// flight. onCommit (optional) runs once the chunk is safely recorded.
func (w *Writer) submit(id keys.ChunkID, data []byte, hint string, packed bool, onCommit func() error) error {
	if _, ok, err := w.p.idx.Chunk(id); err != nil {
		return err
	} else if ok {
		w.mu.Lock()
		w.stats.ChunksDeduped++
		w.mu.Unlock()
		if onCommit != nil {
			return onCommit()
		}
		return nil
	}
	w.mu.Lock()
	if cbs, ok := w.inflight[id]; ok {
		if onCommit != nil {
			w.inflight[id] = append(cbs, onCommit)
		}
		w.stats.ChunksDeduped++
		w.mu.Unlock()
		return nil
	}
	w.inflight[id] = nil
	if onCommit != nil {
		w.inflight[id] = []func() error{onCommit}
	}
	w.mu.Unlock()

	w.g.Go(func() error {
		ref, sealed, err := w.p.storeChunk(w.gctx, id, data, hint, packed)
		if err != nil {
			return err
		}
		if err := w.p.idx.AddChunk(ref); err != nil {
			w.p.cleanup(ref)
			return err
		}
		w.mu.Lock()
		cbs := w.inflight[id]
		delete(w.inflight, id)
		w.stats.ChunksNew++
		w.stats.BytesNew += ref.PlainSize
		w.stats.BytesSealed += ref.SealedSize
		for _, s := range ref.Shards {
			w.stats.BytesUploaded += s.Size
		}
		if sealed.Decision != compress.Compressed {
			w.stats.ChunksRaw++
		}
		w.mu.Unlock()
		for _, cb := range cbs {
			if err := cb(); err != nil {
				return err
			}
		}
		return nil
	})
	return nil
}

// Close flushes pending small files and waits for every upload. After a nil
// return, all Files returned by Add are complete and readable.
func (w *Writer) Close() error {
	if w.closed {
		return w.err
	}
	err := w.flushPack()
	w.closed = true
	if werr := w.g.Wait(); werr != nil {
		err = werr
	}
	w.err = err
	return err
}

// Stats returns the session's statistics so far.
func (w *Writer) Stats() Stats {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.stats
}

// firstError returns the background error that canceled the session, if any.
func (w *Writer) firstError(fallback error) error {
	err := w.g.Wait()
	if err == nil {
		err = fallback
	}
	w.closed, w.err = true, err
	return err
}
