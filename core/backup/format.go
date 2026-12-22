package backup

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"time"

	"github.com/lu2000luk/kild/core/secrets"
)

// The backup object format (version 1). Self-contained: an object plus the
// instance master key (or its recovery code) restore on a fresh host without
// the system database.
//
//	"KILDBKP1"                      8-byte magic
//	uint32 BE header length          ≤ 64 KiB
//	header JSON                      cleartext: Header (what, from where, which key)
//	repeated:                        the payload, chunked AEAD (age's STREAM):
//	  uint32 BE ciphertext length
//	  AES-256-GCM(dataKey, nonce, plaintext chunk, ad = SHA-256(header))
//
// nonce = 11-byte big-endian chunk counter || last-chunk flag (0x00 / 0x01),
// as in age (C2SP age spec, "Payload") and the STREAM construction of Hoang,
// Reyhanitabar, Rogaway and Vizár ("Online Authenticated-Encryption and its
// Nonce-Reuse Misuse-Resistance", CRYPTO 2015). The data key is random per
// backup, so counters never repeat under one key. Every data chunk carries
// flag 0; the stream ends with exactly one chunk with flag 1 holding the
// encrypted Trailer (plaintext SHA-256 and size). Reordered, dropped,
// duplicated or truncated chunks fail to open, and a stream without its final
// chunk is reported as truncated. Binding every chunk to the header hash
// detects a swapped or edited header.
//
// The data key is wrapped with a key derived from the master key by HKDF-SHA256
// (info "kild backup key wrap v1") and AES-256-GCM with the backup id as
// associated data. Backups never contain the master key; Header.KeyID names
// the master key (secrets.MasterKeyID) needed to open it.

// Magic starts every backup object.
const Magic = "KILDBKP1"

// FormatVersion is the header version this binary writes.
const FormatVersion = 1

const (
	maxHeader   = 64 << 10
	tagSize     = 16
	nonceSize   = 12
	maxTrailer  = 4 << 10
	wrapInfo    = "kild backup key wrap v1"
	cipherName  = "aes-256-gcm-stream"
	defaultSize = 64 << 10
)

// Header is the cleartext metadata at the start of every object.
type Header struct {
	Version     int       `json:"v"`
	BackupID    string    `json:"backupId"`
	KeyID       string    `json:"keyId"`      // master key fingerprint (secrets.MasterKeyID)
	WrappedKey  []byte    `json:"wrappedKey"` // nonce || AES-GCM(kek, data key)
	Cipher      string    `json:"cipher"`
	ChunkSize   int       `json:"chunkSize"`
	Compression string    `json:"compression"` // "gzip" or "none"
	Method      string    `json:"method"`      // dump | archive | snapshot | base | wal (the last two: core/pitr)
	Engine      string    `json:"engine,omitempty"`
	EngineVer   string    `json:"engineVersion,omitempty"`
	Image       string    `json:"image,omitempty"`
	ProjectID   string    `json:"projectId,omitempty"`
	EnvID       string    `json:"environmentId,omitempty"`
	ResourceID  string    `json:"resourceId,omitempty"`
	Resource    string    `json:"resourceName,omitempty"`
	CreatedAt   time.Time `json:"createdAt"`
	// Meta carries method-specific facts the restore verifies against
	// (database names, file count).
	Meta map[string]string `json:"meta,omitempty"`
}

// Trailer is the encrypted last chunk.
type Trailer struct {
	SHA256 string `json:"sha256"` // of the plaintext (the compressed stream)
	Bytes  int64  `json:"bytes"`
}

// MasterKeys gives the master key material backups are wrapped with.
// *secrets.Keyring satisfies Primary through PrimaryID/PrimaryKey (see
// KeyringKeys); previous keys come from secrets.LoadPreviousKeys.
type MasterKeys interface {
	// Primary is the key new backups are wrapped with.
	Primary() (id string, key []byte)
	// Lookup returns the master key with this id, or nil.
	Lookup(id string) []byte
}

// ErrWrongKey: the master key the backup needs is not loaded.
var ErrWrongKey = errors.New("backup: master key not available")

// ErrCorrupt: the object is not a backup, was changed, or is truncated.
var ErrCorrupt = errors.New("backup: object corrupt")

func kek(master []byte) ([]byte, error) {
	return hkdf.Key(sha256.New, master, nil, wrapInfo, 32)
}

func gcm(key []byte) (cipher.AEAD, error) {
	b, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(b)
}

func wrapKey(master, dataKey []byte, backupID string) ([]byte, error) {
	k, err := kek(master)
	if err != nil {
		return nil, err
	}
	a, err := gcm(k)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, a.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return a.Seal(nonce, nonce, dataKey, []byte("kild:backup:"+backupID)), nil
}

func unwrapKey(master, wrapped []byte, backupID string) ([]byte, error) {
	k, err := kek(master)
	if err != nil {
		return nil, err
	}
	a, err := gcm(k)
	if err != nil {
		return nil, err
	}
	if len(wrapped) < a.NonceSize()+a.Overhead() {
		return nil, fmt.Errorf("%w: wrapped key too short", ErrCorrupt)
	}
	return a.Open(nil, wrapped[:a.NonceSize()], wrapped[a.NonceSize():], []byte("kild:backup:"+backupID))
}

func nonceFor(counter uint64, last bool) []byte {
	n := make([]byte, nonceSize)
	binary.BigEndian.PutUint64(n[3:11], counter) // 11-byte counter; the top 3 bytes stay 0
	if last {
		n[11] = 1
	}
	return n
}

// Writer encrypts a backup payload. Close writes the final chunk; an object
// whose Writer was not closed is detected as truncated.
type Writer struct {
	w       io.Writer
	aead    cipher.AEAD
	ad      []byte
	buf     []byte
	size    int
	counter uint64
	sum     hash.Hash
	n       int64
	closed  bool
	written int64
}

// NewWriter writes h (filling KeyID, WrappedKey, Cipher, Version, ChunkSize)
// to w and returns the payload writer. chunkSize ≤ 0 means 64 KiB.
func NewWriter(w io.Writer, keys MasterKeys, h *Header, chunkSize int) (*Writer, error) {
	if chunkSize <= 0 {
		chunkSize = defaultSize
	}
	if chunkSize > 16<<20 {
		return nil, fmt.Errorf("backup: chunk size %d is over 16 MiB", chunkSize)
	}
	id, master := keys.Primary()
	if len(master) != 32 {
		return nil, fmt.Errorf("%w: no primary master key loaded", ErrWrongKey)
	}
	dataKey := make([]byte, 32)
	if _, err := rand.Read(dataKey); err != nil {
		return nil, err
	}
	wrapped, err := wrapKey(master, dataKey, h.BackupID)
	if err != nil {
		return nil, err
	}
	h.Version, h.KeyID, h.WrappedKey, h.Cipher, h.ChunkSize = FormatVersion, id, wrapped, cipherName, chunkSize
	if h.CreatedAt.IsZero() {
		h.CreatedAt = time.Now().UTC()
	}
	raw, err := json.Marshal(h)
	if err != nil {
		return nil, err
	}
	if len(raw) > maxHeader {
		return nil, fmt.Errorf("backup: header is %d bytes, over %d", len(raw), maxHeader)
	}
	pre := make([]byte, 0, len(Magic)+4+len(raw))
	pre = append(pre, Magic...)
	pre = binary.BigEndian.AppendUint32(pre, uint32(len(raw)))
	pre = append(pre, raw...)
	if _, err := w.Write(pre); err != nil {
		return nil, err
	}
	a, err := gcm(dataKey)
	if err != nil {
		return nil, err
	}
	ad := sha256.Sum256(raw)
	return &Writer{w: w, aead: a, ad: ad[:], buf: make([]byte, 0, chunkSize), size: chunkSize, sum: sha256.New(), written: int64(len(pre))}, nil
}

func (x *Writer) Write(p []byte) (int, error) {
	if x.closed {
		return 0, errors.New("backup: write after close")
	}
	total := len(p)
	for len(p) > 0 {
		n := min(len(p), x.size-len(x.buf))
		x.buf = append(x.buf, p[:n]...)
		p = p[n:]
		if len(x.buf) == x.size {
			if err := x.flush(false); err != nil {
				return total - len(p), err
			}
		}
	}
	return total, nil
}

func (x *Writer) flush(last bool) error {
	if !last {
		x.sum.Write(x.buf)
		x.n += int64(len(x.buf))
	}
	ct := x.aead.Seal(nil, nonceFor(x.counter, last), x.buf, x.ad)
	x.counter++
	var l [4]byte
	binary.BigEndian.PutUint32(l[:], uint32(len(ct)))
	if _, err := x.w.Write(l[:]); err != nil {
		return err
	}
	if _, err := x.w.Write(ct); err != nil {
		return err
	}
	x.written += int64(4 + len(ct))
	x.buf = x.buf[:0]
	return nil
}

// Close flushes the last data chunk and writes the final chunk with the trailer.
func (x *Writer) Close() error {
	if x.closed {
		return nil
	}
	if len(x.buf) > 0 {
		if err := x.flush(false); err != nil {
			return err
		}
	}
	x.closed = true
	t, _ := json.Marshal(x.Trailer())
	x.buf = append(x.buf[:0], t...)
	return x.flush(true)
}

// Trailer is the plaintext checksum and size so far (final after Close).
func (x *Writer) Trailer() Trailer {
	return Trailer{SHA256: hex.EncodeToString(x.sum.Sum(nil)), Bytes: x.n}
}

// Written is the number of object bytes written (header included).
func (x *Writer) Written() int64 { return x.written }

// ReadHeader reads the magic and header from r and returns the header and
// its raw bytes (the chunk associated data is their hash).
func ReadHeader(r io.Reader) (*Header, []byte, error) {
	pre := make([]byte, len(Magic)+4)
	if _, err := io.ReadFull(r, pre); err != nil {
		return nil, nil, fmt.Errorf("%w: not a Kild backup (too short: %v)", ErrCorrupt, err)
	}
	if string(pre[:len(Magic)]) != Magic {
		return nil, nil, fmt.Errorf("%w: not a Kild backup (no %s magic)", ErrCorrupt, Magic)
	}
	n := binary.BigEndian.Uint32(pre[len(Magic):])
	if n == 0 || n > maxHeader {
		return nil, nil, fmt.Errorf("%w: header length %d is out of range", ErrCorrupt, n)
	}
	raw := make([]byte, n)
	if _, err := io.ReadFull(r, raw); err != nil {
		return nil, nil, fmt.Errorf("%w: header cut short: %v", ErrCorrupt, err)
	}
	var h Header
	if err := json.Unmarshal(raw, &h); err != nil {
		return nil, nil, fmt.Errorf("%w: header is not JSON: %v", ErrCorrupt, err)
	}
	if h.Version > FormatVersion {
		return nil, nil, fmt.Errorf("backup format version %d is newer than this Kild understands (%d): restore it with a newer Kild", h.Version, FormatVersion)
	}
	if h.Cipher != cipherName {
		return nil, nil, fmt.Errorf("%w: unknown cipher %q", ErrCorrupt, h.Cipher)
	}
	return &h, raw, nil
}

// Reader decrypts a backup payload, verifying every chunk, the end of the
// stream and the trailer checksum. Read returns ErrCorrupt (wrapped) on any
// tampering or truncation; a short stream is never silently accepted.
type Reader struct {
	r       io.Reader
	aead    cipher.AEAD
	ad      []byte
	max     int
	counter uint64
	plain   []byte
	sum     hash.Hash
	n       int64
	done    bool
	err     error
	Header  *Header
	Trailer *Trailer
}

// NewReader reads the header from r and opens the payload with the master
// key the header names. A missing key is ErrWrongKey (wrapped) naming the key id.
func NewReader(r io.Reader, keys MasterKeys) (*Reader, error) {
	h, raw, err := ReadHeader(r)
	if err != nil {
		return nil, err
	}
	master := keys.Lookup(h.KeyID)
	if master == nil {
		return nil, fmt.Errorf("%w: this backup was encrypted with master key %s", ErrWrongKey, h.KeyID)
	}
	dataKey, err := unwrapKey(master, h.WrappedKey, h.BackupID)
	if err != nil {
		return nil, fmt.Errorf("%w: the data key does not open with master key %s (wrong key, or the header was changed)", ErrCorrupt, h.KeyID)
	}
	a, err := gcm(dataKey)
	if err != nil {
		return nil, err
	}
	if h.ChunkSize <= 0 || h.ChunkSize > 16<<20 {
		return nil, fmt.Errorf("%w: chunk size %d out of range", ErrCorrupt, h.ChunkSize)
	}
	ad := sha256.Sum256(raw)
	return &Reader{r: r, aead: a, ad: ad[:], max: max(h.ChunkSize, maxTrailer) + tagSize, sum: sha256.New(), Header: h}, nil
}

func (x *Reader) Read(p []byte) (int, error) {
	for len(x.plain) == 0 {
		if x.err != nil {
			return 0, x.err
		}
		if x.done {
			return 0, io.EOF
		}
		x.err = x.next()
	}
	n := copy(p, x.plain)
	x.plain = x.plain[n:]
	return n, nil
}

func (x *Reader) next() error {
	var l [4]byte
	if _, err := io.ReadFull(x.r, l[:]); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return fmt.Errorf("%w: the object ends before its final chunk (truncated upload or download)", ErrCorrupt)
		}
		return err
	}
	n := int(binary.BigEndian.Uint32(l[:]))
	if n < tagSize || n > x.max {
		return fmt.Errorf("%w: chunk %d has length %d", ErrCorrupt, x.counter, n)
	}
	ct := make([]byte, n)
	if _, err := io.ReadFull(x.r, ct); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return fmt.Errorf("%w: chunk %d is cut short (truncated)", ErrCorrupt, x.counter)
		}
		return err
	}
	// Open into a separate buffer: a failed Open wipes its output, and the
	// final chunk is tried again with the last flag.
	if pt, err := x.aead.Open(make([]byte, 0, n-tagSize), nonceFor(x.counter, false), ct, x.ad); err == nil {
		x.counter++
		x.sum.Write(pt)
		x.n += int64(len(pt))
		x.plain = pt
		return nil
	}
	pt, err := x.aead.Open(nil, nonceFor(x.counter, true), ct, x.ad)
	if err != nil {
		return fmt.Errorf("%w: chunk %d fails authentication (changed, reordered or from another backup)", ErrCorrupt, x.counter)
	}
	var t Trailer
	if err := json.Unmarshal(pt, &t); err != nil {
		return fmt.Errorf("%w: trailer is not JSON", ErrCorrupt)
	}
	if got := hex.EncodeToString(x.sum.Sum(nil)); got != t.SHA256 || x.n != t.Bytes {
		return fmt.Errorf("%w: checksum mismatch (got %s over %d bytes, trailer says %s over %d)", ErrCorrupt, got, x.n, t.SHA256, t.Bytes)
	}
	// Nothing may follow the final chunk.
	var one [1]byte
	if k, _ := x.r.Read(one[:]); k > 0 {
		return fmt.Errorf("%w: data after the final chunk", ErrCorrupt)
	}
	x.Trailer, x.done = &t, true
	return nil
}

// staticKeys is MasterKeys over raw keys (tests, the CLI with a recovery code).
type staticKeys struct {
	primaryID string
	all       map[string][]byte
}

// StaticKeys builds MasterKeys from raw 32-byte keys; the first is primary.
func StaticKeys(keys ...[]byte) MasterKeys {
	s := &staticKeys{all: map[string][]byte{}}
	for i, k := range keys {
		id := secrets.MasterKeyID(k)
		if i == 0 {
			s.primaryID = id
		}
		s.all[id] = bytes.Clone(k)
	}
	return s
}

func (s *staticKeys) Primary() (string, []byte) { return s.primaryID, s.all[s.primaryID] }
func (s *staticKeys) Lookup(id string) []byte   { return s.all[id] }

// KeyringKeys serves MasterKeys from the server's keyring, and old master
// keys kept after rotations (secrets.LoadPreviousKeys) for older backups.
type KeyringKeys struct {
	Keyring *secrets.Keyring
	DataDir string
}

func (k KeyringKeys) Primary() (string, []byte) {
	if k.Keyring == nil {
		return "", nil
	}
	return k.Keyring.PrimaryID(), k.Keyring.PrimaryKey()
}

func (k KeyringKeys) Lookup(id string) []byte {
	if pid, key := k.Primary(); pid == id {
		return key
	}
	prev, _ := secrets.LoadPreviousKeys(k.DataDir) // missing files: no previous keys
	for _, p := range prev {
		if secrets.MasterKeyID(p) == id {
			return p
		}
	}
	return nil
}
