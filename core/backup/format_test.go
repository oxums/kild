package backup

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"io"
	"testing"

	"github.com/lu2000luk/kild/core/secrets"
)

func seal(t *testing.T, keys MasterKeys, plain []byte, chunk int) []byte {
	t.Helper()
	var buf bytes.Buffer
	w, err := NewWriter(&buf, keys, &Header{BackupID: "bkp_test", Method: "dump", Engine: "postgres"}, chunk)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(plain); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if w.Written() != int64(buf.Len()) {
		t.Fatalf("Written %d, buffer %d", w.Written(), buf.Len())
	}
	return buf.Bytes()
}

func openAll(keys MasterKeys, obj []byte) ([]byte, *Reader, error) {
	r, err := NewReader(bytes.NewReader(obj), keys)
	if err != nil {
		return nil, nil, err
	}
	out, err := io.ReadAll(r)
	return out, r, err
}

func TestFormatRoundTrip(t *testing.T) {
	keys := StaticKeys(secrets.NewKey())
	for _, n := range []int{0, 1, 1023, 1024, 1025, 5000} {
		plain := make([]byte, n)
		_, _ = rand.Read(plain)
		obj := seal(t, keys, plain, 1024)
		got, r, err := openAll(keys, obj)
		if err != nil {
			t.Fatalf("size %d: %v", n, err)
		}
		if !bytes.Equal(got, plain) {
			t.Fatalf("size %d: plaintext differs", n)
		}
		if r.Trailer == nil || r.Trailer.Bytes != int64(n) || r.Header.Engine != "postgres" {
			t.Fatalf("size %d: trailer %+v header %+v", n, r.Trailer, r.Header)
		}
	}
}

func TestFormatTruncation(t *testing.T) {
	keys := StaticKeys(secrets.NewKey())
	plain := bytes.Repeat([]byte("kild"), 2000)
	obj := seal(t, keys, plain, 1024)
	// Every cut short of the full object must fail, never return a short plaintext silently.
	for cut := len(obj) - 1; cut > 0; cut -= 97 {
		_, _, err := openAll(keys, obj[:cut])
		if !errors.Is(err, ErrCorrupt) {
			t.Fatalf("cut at %d/%d: err = %v, want ErrCorrupt", cut, len(obj), err)
		}
	}
	// Dropping the final chunk exactly at a chunk boundary is still detected.
	h, raw, _ := ReadHeader(bytes.NewReader(obj))
	_ = h
	off := len(Magic) + 4 + len(raw)
	var bounds []int
	for p := off; p < len(obj); {
		bounds = append(bounds, p)
		p += 4 + int(binary.BigEndian.Uint32(obj[p:]))
	}
	last := bounds[len(bounds)-1]
	if _, _, err := openAll(keys, obj[:last]); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("missing final chunk: %v", err)
	}
	// Trailing garbage is refused.
	if _, _, err := openAll(keys, append(bytes.Clone(obj), 0)); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("trailing byte: %v", err)
	}
}

func TestFormatTamper(t *testing.T) {
	keys := StaticKeys(secrets.NewKey())
	plain := bytes.Repeat([]byte("data"), 1000)
	obj := seal(t, keys, plain, 512)
	_, raw, _ := ReadHeader(bytes.NewReader(obj))
	payload := len(Magic) + 4 + len(raw)
	for _, pos := range []int{payload + 10, payload + 600, len(obj) - 5} {
		bad := bytes.Clone(obj)
		bad[pos] ^= 0x40
		if _, _, err := openAll(keys, bad); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("flip at %d: %v", pos, err)
		}
	}
	// Editing the header (it is cleartext) breaks every chunk.
	bad := bytes.Replace(bytes.Clone(obj), []byte(`"engine":"postgres"`), []byte(`"engine":"postgreX"`), 1)
	if _, _, err := openAll(keys, bad); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("header edit: %v", err)
	}
	// Swapping two data chunks fails.
	var bounds []int
	for p := payload; p < len(obj); {
		bounds = append(bounds, p)
		p += 4 + int(binary.BigEndian.Uint32(obj[p:]))
	}
	c0, c1 := obj[bounds[0]:bounds[1]], obj[bounds[1]:bounds[2]]
	swapped := append(append(append(bytes.Clone(obj[:bounds[0]]), c1...), c0...), obj[bounds[2]:]...)
	if _, _, err := openAll(keys, swapped); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("swap: %v", err)
	}
	if _, _, err := openAll(keys, []byte("not a backup at all")); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("garbage: %v", err)
	}
}

func TestFormatWrongKey(t *testing.T) {
	a, b := secrets.NewKey(), secrets.NewKey()
	obj := seal(t, StaticKeys(a), []byte("secret"), 0)
	_, _, err := openAll(StaticKeys(b), obj)
	if !errors.Is(err, ErrWrongKey) {
		t.Fatalf("err = %v, want ErrWrongKey", err)
	}
	if want := secrets.MasterKeyID(a); !bytes.Contains([]byte(err.Error()), []byte(want)) {
		t.Fatalf("error %q does not name key %s", err, want)
	}
	// After a rotation the old key, kept as a previous key, still opens it.
	got, _, err := openAll(StaticKeys(b, a), obj)
	if err != nil || string(got) != "secret" {
		t.Fatalf("with previous key: %q %v", got, err)
	}
}
