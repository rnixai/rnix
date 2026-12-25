package jsonl

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/rnixai/rnix/internal/atomicfile"
)

// CompressedSuffix is appended to the name of a file that Compress replaced.
const CompressedSuffix = ".zst"

// compressWindow is how far back the compressor finds repetitions. Every line of
// steps.jsonl and raw.jsonl repeats the conversation so far, so it must be
// larger than a long line. Readers need this much memory.
const compressWindow = 32 << 20

// ErrChanged is returned by Compress when the file was written to meanwhile.
var ErrChanged = errors.New("file changed while it was being compressed")

// File is an open file, compressed or not. Size and ModTime are those of the
// uncompressed file.
type File struct {
	io.Reader
	Size    int64
	ModTime time.Time

	f   *os.File
	dec *zstd.Decoder
}

// Close closes the file.
func (f *File) Close() error {
	if f.dec != nil {
		f.dec.Close()
	}
	return f.f.Close()
}

// Open opens the file at path, or its compressed form if Compress replaced it.
// Where both exist, an interrupted Compress or Restore left them, and the plain
// file is complete. The error for a missing file satisfies os.IsNotExist.
func Open(path string) (*File, error) {
	file, err := openPlain(path)
	if !errors.Is(err, fs.ErrNotExist) {
		return file, err
	}
	compressed, zerr := openCompressed(path)
	if !errors.Is(zerr, fs.ErrNotExist) {
		return compressed, zerr
	}
	// Restore may have put the plain file back between the two attempts.
	return openPlain(path)
}

// OpenAt is Open, positioned at offset of the uncompressed content.
func OpenAt(path string, offset int64) (*File, error) {
	file, err := Open(path)
	if err != nil {
		return nil, err
	}
	if file.dec == nil {
		_, err = file.f.Seek(offset, io.SeekStart)
	} else {
		_, err = io.CopyN(io.Discard, file.dec, offset)
		if errors.Is(err, io.EOF) { // like seeking past the end
			err = nil
		}
	}
	if err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
}

func openPlain(path string) (*File, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	return &File{Reader: f, Size: info.Size(), ModTime: info.ModTime(), f: f}, nil
}

func openCompressed(path string) (*File, error) {
	f, err := os.Open(path + CompressedSuffix)
	if err != nil {
		return nil, err
	}
	size, modTime, err := statCompressed(f)
	if err == nil {
		_, err = f.Seek(0, io.SeekStart)
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	dec, err := newDecoder(f)
	if err != nil {
		f.Close()
		return nil, err
	}
	return &File{Reader: dec, Size: size, ModTime: modTime, f: f, dec: dec}, nil
}

func newDecoder(r io.Reader) (*zstd.Decoder, error) {
	return zstd.NewReader(r, zstd.WithDecoderConcurrency(1), zstd.WithDecoderLowmem(true))
}

// statCompressed reads the uncompressed size from the start of f.
func statCompressed(f *os.File) (int64, time.Time, error) {
	info, err := f.Stat()
	if err != nil {
		return 0, time.Time{}, err
	}
	buf := make([]byte, zstd.HeaderMaxSize)
	n, err := io.ReadFull(f, buf)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
		return 0, time.Time{}, fmt.Errorf("read %s: %w", f.Name(), err)
	}
	var h zstd.Header
	if err := h.Decode(buf[:n]); err != nil {
		return 0, time.Time{}, fmt.Errorf("read %s: %w", f.Name(), err)
	}
	if !h.HasFCS {
		return 0, time.Time{}, fmt.Errorf("read %s: the uncompressed size is missing", f.Name())
	}
	return int64(h.FrameContentSize), info.ModTime(), nil
}

// Stat returns the size and modification time of the file at path, which are
// the same whether or not it is compressed.
func Stat(path string) (int64, time.Time, error) {
	info, err := os.Stat(path)
	if err == nil {
		return info.Size(), info.ModTime(), nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return 0, time.Time{}, err
	}
	f, zerr := os.Open(path + CompressedSuffix)
	if zerr == nil {
		defer f.Close()
		return statCompressed(f)
	}
	if !errors.Is(zerr, fs.ErrNotExist) {
		return 0, time.Time{}, zerr
	}
	if info, err = os.Stat(path); err != nil {
		return 0, time.Time{}, err
	}
	return info.Size(), info.ModTime(), nil
}

// Exists reports whether there is a file at path, compressed or not.
func Exists(path string) bool {
	if _, err := os.Stat(path); err == nil {
		return true
	}
	if _, err := os.Stat(path + CompressedSuffix); err == nil {
		return true
	}
	_, err := os.Stat(path)
	return err == nil
}

// Compress replaces the file at path with a compressed one, which Open and Stat
// find under the same path and OpenAppend turns back. It returns the bytes saved.
//
// The compressed copy is read back in full before the original is removed. commit
// runs the replacement, and lets the caller make sure that nobody starts writing
// to the file during it; it may decide not to call replace.
func Compress(ctx context.Context, path string, commit func(replace func() error) error) (saved int64, err error) {
	src, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer src.Close()
	before, err := src.Stat()
	if err != nil {
		return 0, err
	}
	target := path + CompressedSuffix
	// Left behind by a daemon that died here.
	entries, _ := os.ReadDir(filepath.Dir(target))
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), filepath.Base(target)+".") && strings.HasSuffix(e.Name(), ".tmp") {
			_ = os.Remove(filepath.Join(filepath.Dir(target), e.Name()))
		}
	}
	tmp, err := atomicfile.Create(target, 0o600)
	if err != nil {
		return 0, err
	}
	defer func() {
		tmp.Close()
		_ = os.Remove(tmp.Name()) // fails once renamed
	}()

	enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedDefault),
		zstd.WithWindowSize(compressWindow), zstd.WithEncoderConcurrency(1))
	if err != nil {
		return 0, err
	}
	enc.ResetContentSize(tmp, before.Size())
	n, err := io.Copy(enc, ctxReader{ctx, src})
	if cerr := enc.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return 0, err
	}
	if n != before.Size() {
		return 0, ErrChanged
	}
	if err := verify(ctx, tmp.Name(), n); err != nil {
		return 0, fmt.Errorf("verify the compressed copy of %s: %w", path, err)
	}
	if err := tmp.Sync(); err != nil {
		return 0, err
	}
	info, err := tmp.Stat()
	if err != nil {
		return 0, err
	}
	if err := tmp.Close(); err != nil {
		return 0, err
	}
	if err := os.Chtimes(tmp.Name(), before.ModTime(), before.ModTime()); err != nil {
		return 0, err
	}
	src.Close() // Windows cannot remove an open file

	err = commit(func() error {
		now, err := os.Stat(path)
		if err != nil {
			return err
		}
		if now.Size() != before.Size() || !now.ModTime().Equal(before.ModTime()) {
			return ErrChanged
		}
		if err := os.Rename(tmp.Name(), target); err != nil {
			return err
		}
		if err := os.Remove(path); err != nil {
			_ = os.Remove(target)
			return err
		}
		saved = before.Size() - info.Size()
		return nil
	})
	return saved, err
}

// verify reads the compressed file back; the decoder checks its checksum.
func verify(ctx context.Context, name string, size int64) error {
	f, err := os.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	dec, err := newDecoder(f)
	if err != nil {
		return err
	}
	defer dec.Close()
	n, err := io.Copy(io.Discard, ctxReader{ctx, dec})
	if err == nil && n != size {
		err = fmt.Errorf("%d bytes instead of %d", n, size)
	}
	return err
}

// Restore turns the file at path back into a plain one if Compress replaced it.
func Restore(path string) error {
	compressed := path + CompressedSuffix
	if _, err := os.Stat(path); err == nil {
		// The plain file is complete and may have grown: never use the other.
		if err := os.Remove(compressed); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	src, err := openCompressed(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	defer src.Close()
	tmp, err := atomicfile.Create(path, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		tmp.Close()
		_ = os.Remove(tmp.Name()) // fails once renamed
	}()
	if _, err := io.Copy(tmp, src); err != nil {
		return fmt.Errorf("decompress %s: %w", compressed, err)
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chtimes(tmp.Name(), src.ModTime, src.ModTime); err != nil {
		return err
	}
	src.Close()
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	return os.Remove(compressed)
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (r ctxReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}
