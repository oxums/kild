// Package dr is Kild's instance export, import and disaster recovery
// (docs/08-data-and-storage.md, "Backups" › "The Kild instance"). The archive
// format is described in README.md next to this file.
package dr

import (
	"bufio"
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"golang.org/x/crypto/scrypt"

	"github.com/lu2000luk/kild/core/secrets"
)

// Magic is the first line of every archive.
const Magic = "KILDX/1\n"

// FormatVersion is the archive layout this binary writes and reads.
const FormatVersion = 1

// Ext is the archive file extension.
const Ext = ".kildx"

const (
	chunkSize   = 64 << 10 // plaintext bytes per payload chunk (age's STREAM size)
	tagSize     = 16
	maxHeader   = 1 << 20
	maxScryptN  = 22 // refuse scrypt work factors above 2^22 when reading (a hostile header could ask for hours of CPU)
	cipherName  = "AES-256-GCM-STREAM-64K"
	infoWrap    = "kildx/v1 wrap master"
	infoPayload = "kildx/v1 payload"
	scryptLabel = "kildx/v1/scrypt"
)

// Recipient wraps the archive's data key for one way of opening it.
type Recipient struct {
	Type  string `json:"type"`            // "master" or "scrypt"
	KeyID string `json:"keyId,omitempty"` // master: secrets.MasterKeyID of the master key
	Salt  []byte `json:"salt,omitempty"`  // scrypt
	LogN  int    `json:"logN,omitempty"`  // scrypt work factor, base-2 log
	Body  []byte `json:"body"`            // nonce || AES-GCM(wrap key, data key)
}

// Sizes are the plaintext byte counts per part (before encryption).
type Sizes struct {
	DB         int64 `json:"db"`
	Config     int64 `json:"config"`
	Components int64 `json:"components"`
	Volumes    int64 `json:"volumes"`
	Total      int64 `json:"total"`
	Tables     int   `json:"tables"`
	Rows       int64 `json:"rows"`
}

// Header is the archive's cleartext header: enough to tell what the archive
// is, whether this binary can import it and which key opens it, without any key.
// It is authenticated: the payload key is derived from its exact bytes.
type Header struct {
	Format        int         `json:"format"`
	KildVersion   string      `json:"kildVersion"`
	Created       time.Time   `json:"created"`
	InstanceID    string      `json:"instanceId"`
	InstanceName  string      `json:"instanceName"`
	Engine        string      `json:"engine"`
	SchemaVersion int64       `json:"schemaVersion"`
	Includes      []string    `json:"includes"` // "db", "config", "components", "volumes"
	Sizes         Sizes       `json:"sizes"`
	Redacted      []string    `json:"redacted,omitempty"` // instance.yaml keys left out (secrets)
	Cipher        string      `json:"cipher"`
	Nonce         []byte      `json:"nonce"`
	Recipients    []Recipient `json:"recipients"`
}

// KeyIDs lists the master key ids that open the archive.
func (h *Header) KeyIDs() []string {
	var out []string
	for _, r := range h.Recipients {
		if r.Type == "master" {
			out = append(out, r.KeyID)
		}
	}
	return out
}

// HasPassphrase reports whether a passphrase also opens the archive.
func (h *Header) HasPassphrase() bool {
	for _, r := range h.Recipients {
		if r.Type == "scrypt" {
			return true
		}
	}
	return false
}

// Keys are what may open an archive: a master key, a passphrase, or both.
type Keys struct {
	Master     []byte
	Passphrase []byte
}

func gcm(key []byte) cipher.AEAD {
	b, err := aes.NewCipher(key)
	if err != nil {
		panic(err) // keys are always 32 bytes here
	}
	a, err := cipher.NewGCM(b)
	if err != nil {
		panic(err)
	}
	return a
}

func derive(secret, salt []byte, info string) []byte {
	k, err := hkdf.Key(sha256.New, secret, salt, info, 32)
	if err != nil {
		panic(err) // only fails for absurd lengths
	}
	return k
}

func wrap(wrapKey, dataKey []byte, ad string) []byte {
	a := gcm(wrapKey)
	nonce := make([]byte, a.NonceSize())
	_, _ = rand.Read(nonce)
	return a.Seal(nonce, nonce, dataKey, []byte(ad))
}

func unwrap(wrapKey, body []byte, ad string) ([]byte, bool) {
	a := gcm(wrapKey)
	if len(body) < a.NonceSize()+tagSize {
		return nil, false
	}
	k, err := a.Open(nil, body[:a.NonceSize()], body[a.NonceSize():], []byte(ad))
	return k, err == nil && len(k) == 32
}

func scryptKey(pass, salt []byte, logN int) ([]byte, error) {
	return scrypt.Key(pass, append([]byte(scryptLabel), salt...), 1<<logN, 8, 1, 32)
}

// newRecipients wraps a fresh data key for the master key and, when given, a passphrase.
func newRecipients(k Keys, logN int) (dataKey []byte, rs []Recipient, err error) {
	if len(k.Master) != secrets.KeySize {
		return nil, nil, errors.New("dr: an export needs the instance master key")
	}
	dataKey = secrets.NewKey()
	id := secrets.MasterKeyID(k.Master)
	rs = append(rs, Recipient{Type: "master", KeyID: id, Body: wrap(derive(k.Master, nil, infoWrap), dataKey, "master "+id)})
	if len(k.Passphrase) > 0 {
		salt := make([]byte, 16)
		_, _ = rand.Read(salt)
		wk, err := scryptKey(k.Passphrase, salt, logN)
		if err != nil {
			return nil, nil, err
		}
		rs = append(rs, Recipient{Type: "scrypt", Salt: salt, LogN: logN, Body: wrap(wk, dataKey, "scrypt")})
	}
	return dataKey, rs, nil
}

// openDataKey finds a recipient the keys open.
func openDataKey(h *Header, k Keys) ([]byte, error) {
	for _, r := range h.Recipients {
		switch {
		case r.Type == "master" && len(k.Master) == secrets.KeySize && r.KeyID == secrets.MasterKeyID(k.Master):
			if dk, ok := unwrap(derive(k.Master, nil, infoWrap), r.Body, "master "+r.KeyID); ok {
				return dk, nil
			}
		case r.Type == "scrypt" && len(k.Passphrase) > 0:
			if r.LogN < 10 || r.LogN > maxScryptN {
				return nil, &Error{Code: "bad_header", What: "The archive asks for an unsafe passphrase work factor",
					Why: fmt.Sprintf("scrypt 2^%d is outside 2^10…2^%d, so the header was made by something other than kild or was edited.", r.LogN, maxScryptN),
					Fix: "Open it with the master key (--recovery-key-file or --recovery-code) instead."}
			}
			wk, err := scryptKey(k.Passphrase, r.Salt, r.LogN)
			if err != nil {
				return nil, err
			}
			if dk, ok := unwrap(wk, r.Body, "scrypt"); ok {
				return dk, nil
			}
		}
	}
	return nil, wrongKey(h, k)
}

func wrongKey(h *Header, k Keys) error {
	need := "the master key " + join(h.KeyIDs())
	if h.HasPassphrase() {
		need += " or its passphrase"
	}
	have := "no key"
	switch {
	case len(k.Master) > 0 && len(k.Passphrase) > 0:
		have = "master key " + secrets.MasterKeyID(k.Master) + " and a passphrase that does not match"
	case len(k.Master) > 0:
		have = "master key " + secrets.MasterKeyID(k.Master)
	case len(k.Passphrase) > 0:
		have = "a passphrase that does not match"
	}
	return &Error{Code: "wrong_key", What: "This key does not open the export",
		Why: fmt.Sprintf("The export of %q (%s) is encrypted for %s; you gave %s.", h.InstanceName, h.Created.Format(time.RFC3339), need, have),
		Fix: "Use the recovery key of that instance: the file kild-recovery-key-" + first(h.KeyIDs()) + ".txt offered during setup (or Settings › Security › Recovery key on the old server, or `kild secrets recovery-key` there). " +
			"Pass it with --recovery-key-file <file>, --recovery-code \"XXXX-…\" or KILD_MASTER_KEY. After a master key rotation, use the key that was current when the export was made."}
}

func join(ids []string) string {
	if len(ids) == 0 {
		return "(none)"
	}
	s := ids[0]
	for _, id := range ids[1:] {
		s += ", " + id
	}
	return s
}

func first(ids []string) string {
	if len(ids) == 0 {
		return "<key id>"
	}
	return ids[0]
}

// writeHeader writes the magic line and the header JSON line, returning the
// exact bytes that bind the payload key.
func writeHeader(w io.Writer, h *Header) ([]byte, error) {
	raw, err := json.Marshal(h)
	if err != nil {
		return nil, err
	}
	raw = append(raw, '\n')
	if _, err := io.WriteString(w, Magic); err != nil {
		return nil, err
	}
	_, err = w.Write(raw)
	return raw, err
}

// ReadHeader reads the cleartext header. The returned reader is positioned at the payload.
func ReadHeader(r io.Reader) (*Header, []byte, *bufio.Reader, error) {
	br := bufio.NewReaderSize(r, chunkSize+tagSize+1)
	magic := make([]byte, len(Magic))
	if _, err := io.ReadFull(br, magic); err != nil || string(magic) != Magic {
		return nil, nil, nil, &Error{Code: "not_an_export", What: "Not a Kild export",
			Why: "The file does not start with " + fmt.Sprintf("%q", Magic) + "; it is another kind of file, or empty, or an interrupted download.",
			Fix: "Pass a .kildx file made by `kild export` or downloaded from Settings › Backups › Instance."}
	}
	var line []byte
	for {
		part, err := br.ReadSlice('\n')
		line = append(line, part...)
		if err == nil {
			break
		}
		if !errors.Is(err, bufio.ErrBufferFull) || len(line) > maxHeader {
			return nil, nil, nil, &Error{Code: "bad_header", What: "The export header is damaged", Why: "It could not be read: " + err.Error() + ".",
				Fix: "Download or copy the export again and compare its sha256 with the one printed when it was made."}
		}
	}
	h := &Header{}
	if err := json.Unmarshal(bytes.TrimSuffix(line, []byte("\n")), h); err != nil {
		return nil, nil, nil, &Error{Code: "bad_header", What: "The export header is damaged", Why: err.Error(),
			Fix: "Download or copy the export again and compare its sha256 with the one printed when it was made."}
	}
	if h.Format != FormatVersion || h.Cipher != cipherName {
		return nil, nil, nil, &Error{Code: "newer_format", What: "This export uses a format this kild cannot read",
			Why: fmt.Sprintf("It is format %d (%s) from kild %s; this kild reads format %d.", h.Format, h.Cipher, h.KildVersion, FormatVersion),
			Fix: "Install kild " + h.KildVersion + " or newer and import with it:", Cmd: upgradeCmd(h.KildVersion)}
	}
	return h, line, br, nil
}

// upgradeCmd is the install command for at least version v.
func upgradeCmd(v string) string {
	v, _, _ = strings.Cut(v, "+") // a release's address has no "+commit"
	return "curl -fsSL https://cdn.lu2000luk.com/kild/install.sh | sh -s -- --version " + v
}

// ---- payload: chunked AEAD (age's STREAM construction, with AES-GCM) ----

func payloadKey(dataKey, header []byte) []byte {
	sum := sha256.Sum256(header)
	return derive(dataKey, sum[:], infoPayload)
}

func chunkNonce(counter uint64, last bool) []byte {
	n := make([]byte, 12)
	binary.BigEndian.PutUint64(n[3:11], counter) // 11-byte big-endian counter; the top 3 bytes stay 0
	if last {
		n[11] = 1
	}
	return n
}

// sealWriter encrypts 64 KiB chunks; Close writes the final chunk.
type sealWriter struct {
	w   io.Writer
	a   cipher.AEAD
	buf []byte
	n   uint64
	out []byte
}

func newSealWriter(w io.Writer, key []byte) *sealWriter {
	return &sealWriter{w: w, a: gcm(key), buf: make([]byte, 0, chunkSize), out: make([]byte, 0, chunkSize+tagSize)}
}

func (s *sealWriter) Write(p []byte) (int, error) {
	total := len(p)
	for len(p) > 0 {
		if len(s.buf) == chunkSize { // a full chunk is flushed only once more data proves it is not the last
			if err := s.flush(false); err != nil {
				return total - len(p), err
			}
		}
		n := copy(s.buf[len(s.buf):chunkSize], p)
		s.buf, p = s.buf[:len(s.buf)+n], p[n:]
	}
	return total, nil
}

func (s *sealWriter) flush(last bool) error {
	s.out = s.a.Seal(s.out[:0], chunkNonce(s.n, last), s.buf, nil)
	s.n++
	s.buf = s.buf[:0]
	_, err := s.w.Write(s.out)
	return err
}

func (s *sealWriter) Close() error { return s.flush(true) }

// openReader decrypts the payload and fails unless it ends with a valid final chunk.
type openReader struct {
	r    *bufio.Reader
	a    cipher.AEAD
	n    uint64
	buf  []byte
	in   []byte
	done bool
}

func newOpenReader(r *bufio.Reader, key []byte) *openReader {
	return &openReader{r: r, a: gcm(key), in: make([]byte, chunkSize+tagSize)}
}

var errTruncated = &Error{Code: "truncated", What: "The export is incomplete",
	Why: "It ends before its final encrypted chunk, or that chunk is cut short: the download or copy was interrupted, or the disk filled up while it was written.",
	Fix: "Download or copy it again (`kild export` resumes downloads) and compare its sha256 with the one printed when it was made."}

var errTampered = &Error{Code: "tampered", What: "The export is damaged or was modified",
	Why: "An encrypted chunk failed its integrity check, so its content cannot be trusted.",
	Fix: "Use another copy of the export and compare its sha256 with the one printed when it was made. Never import a modified file."}

func (o *openReader) Read(p []byte) (int, error) {
	for len(o.buf) == 0 {
		if o.done {
			return 0, io.EOF
		}
		n, err := io.ReadFull(o.r, o.in)
		switch {
		case errors.Is(err, io.EOF):
			return 0, errTruncated
		case errors.Is(err, io.ErrUnexpectedEOF):
			o.done = true
		case err != nil:
			return 0, err
		default:
			if _, perr := o.r.Peek(1); errors.Is(perr, io.EOF) {
				o.done = true
			}
		}
		if n < tagSize {
			return 0, errTruncated
		}
		pt, oerr := o.a.Open(o.in[:0:0], chunkNonce(o.n, o.done), o.in[:n], nil)
		if oerr != nil {
			if o.done {
				// Cut at a chunk boundary (a valid non-final chunk ends the file), or cut mid-chunk:
				// a short last chunk that fails is far more often an interrupted copy than an edit.
				if _, e2 := o.a.Open(nil, chunkNonce(o.n, false), o.in[:n], nil); e2 == nil || n < len(o.in) {
					return 0, errTruncated
				}
			}
			return 0, errTampered
		}
		o.n++
		o.buf = pt
	}
	n := copy(p, o.buf)
	o.buf = o.buf[n:]
	return n, nil
}

// newArchiveWriter fills in h's crypto fields, writes the header and returns
// the payload writer; its Close writes the final chunk (the caller closes w).
func newArchiveWriter(w io.Writer, h *Header, k Keys, logN int) (io.WriteCloser, error) {
	dk, rs, err := newRecipients(k, logN)
	if err != nil {
		return nil, err
	}
	h.Format, h.Cipher, h.Recipients, h.Nonce = FormatVersion, cipherName, rs, make([]byte, 16)
	_, _ = rand.Read(h.Nonce) // makes the payload key unique even for identical headers
	raw, err := writeHeader(w, h)
	if err != nil {
		return nil, err
	}
	return newSealWriter(w, payloadKey(dk, raw)), nil
}

// OpenArchive reads the header, opens the data key with k and returns the
// decrypted payload (a tar stream). Reading it to the end verifies every
// chunk; an incomplete or modified archive fails with an *Error.
func OpenArchive(r io.Reader, k Keys) (*Header, io.Reader, error) {
	h, raw, br, err := ReadHeader(r)
	if err != nil {
		return nil, nil, err
	}
	dk, err := openDataKey(h, k)
	if err != nil {
		return h, nil, err
	}
	return h, newOpenReader(br, payloadKey(dk, raw)), nil
}
