// Package compress implements Waha Pool's adaptive per-chunk zstd compression.
//
// Compression always happens before encryption (encrypted data does not
// compress). Data that is already compressed (known file types, or data that
// fails a quick sample test) is stored raw to save CPU on both write and read.
package compress

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/klauspost/compress/zstd"
)

// Mode selects when compression is attempted.
type Mode string

const (
	// Adaptive skips known-compressed types and data that fails the sample
	// test, and stores data raw when compression saves too little.
	Adaptive Mode = "adaptive"
	// Always compresses everything (still stores raw if it would grow).
	Always Mode = "always"
	// Never stores everything raw.
	Never Mode = "never"
)

// Config configures a Compressor.
type Config struct {
	// Level is a zstd level (1–22). 0 means the default, 3. The pure-Go
	// encoder maps levels onto four speed tiers.
	Level int
	Mode  Mode
	// MaxDecodedSize bounds decompression output (zip-bomb protection).
	MaxDecodedSize int
}

// DefaultConfig returns zstd level 3 in adaptive mode.
func DefaultConfig() Config {
	return Config{Level: 3, Mode: Adaptive, MaxDecodedSize: 64 << 20}
}

// FastConfig is the "fast" mode: the fastest zstd tier.
func FastConfig() Config {
	c := DefaultConfig()
	c.Level = 1
	return c
}

// Decision explains why a chunk was or wasn't compressed (for stats and logs).
type Decision string

const (
	Compressed      Decision = "compressed"
	SkippedByType   Decision = "skipped-known-type"
	SkippedBySample Decision = "skipped-sample-test"
	SkippedNoGain   Decision = "skipped-no-gain"
	SkippedByMode   Decision = "skipped-mode-never"
	SkippedTooSmall Decision = "skipped-too-small"
)

const (
	minCompressBytes = 64
	sampleSize       = 32 << 10
	sampleThreshold  = 3 * sampleSize // only sample chunks larger than this
	// A sample must shrink to below 95% to count as compressible.
	sampleMaxRatio = 0.95
	// The whole chunk must save at least 1/64 (~1.6%) to be stored compressed.
	minSavingsDivisor = 64
)

// Compressor is safe for concurrent use.
type Compressor struct {
	cfg    Config
	enc    *zstd.Encoder
	sample *zstd.Encoder
	dec    *zstd.Decoder
}

// New creates a Compressor.
func New(cfg Config) (*Compressor, error) {
	if cfg.Level == 0 {
		cfg.Level = 3
	}
	if cfg.Mode == "" {
		cfg.Mode = Adaptive
	}
	if cfg.MaxDecodedSize <= 0 {
		cfg.MaxDecodedSize = DefaultConfig().MaxDecodedSize
	}
	switch cfg.Mode {
	case Adaptive, Always, Never:
	default:
		return nil, fmt.Errorf("compress: unknown mode %q", cfg.Mode)
	}
	if cfg.Level < 1 || cfg.Level > 22 {
		return nil, fmt.Errorf("compress: level %d out of range 1–22", cfg.Level)
	}
	enc, err := zstd.NewWriter(nil,
		zstd.WithEncoderLevel(zstd.EncoderLevelFromZstd(cfg.Level)),
		zstd.WithEncoderConcurrency(1),
		zstd.WithEncoderCRC(false), // integrity is covered by AEAD and checksums
	)
	if err != nil {
		return nil, err
	}
	sample, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest), zstd.WithEncoderConcurrency(1))
	if err != nil {
		return nil, err
	}
	dec, err := zstd.NewReader(nil,
		zstd.WithDecoderConcurrency(0),
		zstd.WithDecoderMaxMemory(uint64(cfg.MaxDecodedSize)), //nolint:gosec // validated positive above
	)
	if err != nil {
		return nil, err
	}
	return &Compressor{cfg: cfg, enc: enc, sample: sample, dec: dec}, nil
}

// Config returns the effective configuration.
func (c *Compressor) Config() Config { return c.cfg }

// Compress returns the zstd-compressed data and Compressed, or data itself
// and the reason it was left raw. nameHint is an optional file name used for
// the known-type check; pass "" for packs of small files.
func (c *Compressor) Compress(data []byte, nameHint string) ([]byte, Decision) {
	switch {
	case c.cfg.Mode == Never:
		return data, SkippedByMode
	case len(data) < minCompressBytes:
		return data, SkippedTooSmall
	case c.cfg.Mode == Adaptive && IsKnownCompressed(nameHint):
		return data, SkippedByType
	case c.cfg.Mode == Adaptive && !c.samplesCompress(data):
		return data, SkippedBySample
	}
	out := c.enc.EncodeAll(data, make([]byte, 0, len(data)))
	if len(out) >= len(data)-len(data)/minSavingsDivisor {
		return data, SkippedNoGain
	}
	return out, Compressed
}

// Decompress reverses Compress. plainSize must be the exact original size,
// which bounds memory use and is checked.
func (c *Compressor) Decompress(data []byte, plainSize int) ([]byte, error) {
	if plainSize < 0 || plainSize > c.cfg.MaxDecodedSize {
		return nil, fmt.Errorf("compress: declared size %d exceeds limit %d", plainSize, c.cfg.MaxDecodedSize)
	}
	out, err := c.dec.DecodeAll(data, make([]byte, 0, plainSize))
	if err != nil {
		return nil, fmt.Errorf("compress: %w", err)
	}
	if len(out) != plainSize {
		return nil, errors.New("compress: decompressed size mismatch")
	}
	return out, nil
}

// samplesCompress compresses three small samples (start, middle, end) with
// the fastest level and reports whether they shrink meaningfully.
func (c *Compressor) samplesCompress(data []byte) bool {
	if len(data) <= sampleThreshold {
		return true // small enough to just try
	}
	mid := len(data)/2 - sampleSize/2
	var in, out int
	buf := make([]byte, 0, sampleSize)
	for _, off := range []int{0, mid, len(data) - sampleSize} {
		s := data[off : off+sampleSize]
		buf = c.sample.EncodeAll(s, buf[:0])
		in += len(s)
		out += len(buf)
	}
	return float64(out) < float64(in)*sampleMaxRatio
}

// knownCompressed lists file extensions whose content is already compressed
// or encrypted. Matching chunks are not even sampled.
var knownCompressed = map[string]bool{
	// images
	".jpg": true, ".jpeg": true, ".png": true, ".gif": true, ".webp": true,
	".heic": true, ".heif": true, ".avif": true, ".jxl": true,
	// video
	".mp4": true, ".m4v": true, ".mkv": true, ".mov": true, ".avi": true,
	".webm": true, ".wmv": true, ".flv": true, ".3gp": true,
	// audio
	".mp3": true, ".aac": true, ".m4a": true, ".ogg": true, ".opus": true,
	".flac": true, ".wma": true,
	// archives and compressed streams
	".zip": true, ".gz": true, ".tgz": true, ".bz2": true, ".tbz2": true,
	".xz": true, ".txz": true, ".zst": true, ".zstd": true, ".7z": true,
	".rar": true, ".lz4": true, ".lzma": true, ".br": true, ".cab": true,
	// zip-based documents and packages
	".docx": true, ".xlsx": true, ".pptx": true, ".odt": true, ".ods": true,
	".odp": true, ".epub": true, ".jar": true, ".apk": true, ".ipa": true,
	".aab": true, ".xpi": true, ".nupkg": true, ".whl": true,
	// disk images and installers that are compressed
	".dmg": true, ".msi": true, ".pkg": true, ".appimage": true, ".snap": true,
	// fonts
	".woff": true, ".woff2": true,
	// encrypted
	".gpg": true, ".age": true, ".kdbx": true,
}

// IsKnownCompressed reports whether a file name has an extension whose
// content is normally already compressed.
func IsKnownCompressed(name string) bool {
	if name == "" {
		return false
	}
	return knownCompressed[strings.ToLower(filepath.Ext(name))]
}
