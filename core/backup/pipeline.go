package backup

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/lu2000luk/kild/core/config"
)

// WriteResult describes an object written by a Sink.
type WriteResult struct {
	PlainBytes  int64  // bytes the source produced (before compression)
	StoredBytes int64  // object size at the destination
	SHA256      string // of the compressed plaintext (the trailer's checksum)
	KeyID       string // master key the data key is wrapped with
}

// Sink streams a backup into a destination: source bytes → gzip → chunked
// AEAD → Destination.Put, through a pipe, so nothing is held in memory
// beyond a chunk and a part buffer. Close finishes the object and waits for
// the upload; Abort cancels it (the destination discards the partial object).
type Sink struct {
	pw     *io.PipeWriter
	enc    *Writer
	gz     *gzip.Writer
	in     *countWriter
	done   chan error
	closed bool
	keyID  string
}

// NewSink starts writing key at dest. h is completed (key id, wrapped key)
// and written as the object header. compress=false skips gzip (dumps that
// are compressed already).
func (s *Service) NewSink(ctx context.Context, dest Destination, key string, h *Header, compress bool) (*Sink, error) {
	if s.o.Keys == nil {
		return nil, fmt.Errorf("%w: the server has no master keyring", ErrWrongKey)
	}
	pr, pw := io.Pipe()
	level := setGzip.Get(s.cfg, config.Instance)
	if !compress || level == 0 {
		h.Compression = "none"
	} else {
		h.Compression = "gzip"
	}
	done := make(chan error, 1)
	// The reader must run before NewWriter writes the header into the pipe.
	go func() {
		err := dest.Put(ctx, key, pr, -1)
		_ = pr.CloseWithError(errors.Join(err, io.ErrClosedPipe)) // unblock the writer if Put gave up early
		done <- err
	}()
	enc, err := NewWriter(pw, s.o.Keys, h, setChunk.Get(s.cfg, config.Instance))
	if err != nil {
		_ = pw.CloseWithError(err) // Put sees the error and stores nothing
		<-done                     //nolint:errcheck // Put fails with our error, already returned
		return nil, err
	}
	k := &Sink{pw: pw, enc: enc, done: done, keyID: h.KeyID}
	var w io.Writer = enc
	if h.Compression == "gzip" {
		k.gz, _ = gzip.NewWriterLevel(enc, level) // level is range-checked by the setting
		w = k.gz
	}
	k.in = &countWriter{w: w}
	return k, nil
}

// Write feeds source bytes.
func (k *Sink) Write(p []byte) (int, error) { return k.in.Write(p) }

// Close finishes the stream and waits for the destination to store it.
func (k *Sink) Close() (WriteResult, error) {
	if k.closed {
		return WriteResult{}, errors.New("backup: sink closed twice")
	}
	k.closed = true
	var err error
	if k.gz != nil {
		err = k.gz.Close()
	}
	if err == nil {
		err = k.enc.Close()
	}
	_ = k.pw.CloseWithError(err)
	if perr := <-k.done; perr != nil {
		return WriteResult{}, perr
	}
	if err != nil {
		return WriteResult{}, err
	}
	t := k.enc.Trailer()
	return WriteResult{PlainBytes: k.in.n, StoredBytes: k.enc.Written(), SHA256: t.SHA256, KeyID: k.keyID}, nil
}

// Abort cancels the upload with cause.
func (k *Sink) Abort(cause error) {
	if k.closed {
		return
	}
	k.closed = true
	if cause == nil {
		cause = errors.New("backup aborted")
	}
	_ = k.pw.CloseWithError(cause)
	<-k.done //nolint:errcheck // Put fails with the abort cause, already known
}

// Source is a decrypting, decompressing reader of a backup object. Reading
// it to EOF verifies every chunk and the trailer checksum; any tampering or
// truncation is an error wrapping ErrCorrupt, never a silent short read.
type Source struct {
	Header *Header
	body   io.ReadCloser
	dec    *Reader
	r      io.Reader
}

// Open opens key at dest for reading. A missing master key is a *Problem
// naming the key id the backup needs.
func (s *Service) Open(ctx context.Context, dest Destination, key string) (*Source, error) {
	body, err := dest.Get(ctx, key, 0, -1)
	if err != nil {
		return nil, err
	}
	keys := s.o.Keys
	if keys == nil {
		keys = StaticKeys()
	}
	dec, err := NewReader(body, keys)
	if err != nil {
		_ = body.Close()
		if errors.Is(err, ErrWrongKey) {
			h, _, _ := ReadHeaderFrom(ctx, dest, key)
			id := "unknown"
			if h != nil {
				id = h.KeyID
			}
			return nil, s.wrongKey(id, err)
		}
		return nil, corrupt(err)
	}
	src := &Source{Header: dec.Header, body: body, dec: dec, r: dec}
	if dec.Header.Compression == "gzip" {
		gz, err := gzip.NewReader(dec)
		if err != nil {
			_ = body.Close()
			return nil, corrupt(err)
		}
		src.r = gz
	}
	return src, nil
}

func (x *Source) Read(p []byte) (int, error) {
	n, err := x.r.Read(p)
	if errors.Is(err, io.EOF) && x.dec.Trailer == nil {
		// gzip stopped at its own end: read on to the final chunk so the
		// trailer checksum is verified before EOF is reported.
		if _, derr := io.Copy(io.Discard, x.dec); derr != nil {
			return n, corrupt(derr)
		}
		if x.dec.Trailer == nil {
			return n, corrupt(fmt.Errorf("%w: no trailer", ErrCorrupt))
		}
	}
	if err != nil && !errors.Is(err, io.EOF) {
		return n, corrupt(err)
	}
	return n, err
}

func (x *Source) Close() error { return x.body.Close() }

// ReadHeaderFrom reads only an object's cleartext header (the first bytes).
func ReadHeaderFrom(ctx context.Context, dest Destination, key string) (*Header, []byte, error) {
	body, err := dest.Get(ctx, key, 0, maxHeader+64)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = body.Close() }()
	return ReadHeader(body)
}

// damagedFix is what helps when a backup itself is damaged.
const damagedFix = "Restore an older backup (kild backup list). If several are damaged, test the destination (kild backup destinations test <name>) for a failing disk or a proxy that alters uploads."

func corrupt(err error) error {
	var p *Problem
	if errors.As(err, &p) || !errors.Is(err, ErrCorrupt) && !errors.Is(err, gzip.ErrHeader) && !errors.Is(err, gzip.ErrChecksum) {
		return err
	}
	return problemf("backup_corrupt", "The backup object is damaged", err.Error()+".", damagedFix, err)
}
