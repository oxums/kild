package dr

import (
	"bytes"
	"crypto/rand"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/lu2000luk/kild/core/secrets"
)

func seal(t *testing.T, payload []byte, k Keys) []byte {
	t.Helper()
	var buf bytes.Buffer
	w, err := newArchiveWriter(&buf, &Header{InstanceName: "test", KildVersion: "1.2.3"}, k, 10)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func open(archive []byte, k Keys) ([]byte, error) {
	_, r, err := OpenArchive(bytes.NewReader(archive), k)
	if err != nil {
		return nil, err
	}
	return io.ReadAll(r)
}

func code(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}

func TestStreamRoundTrip(t *testing.T) {
	master := secrets.NewKey()
	for _, n := range []int{0, 1, chunkSize - 1, chunkSize, chunkSize + 1, 3 * chunkSize, 3*chunkSize + 77} {
		p := make([]byte, n)
		_, _ = rand.Read(p)
		got, err := open(seal(t, p, Keys{Master: master}), Keys{Master: master})
		if err != nil || !bytes.Equal(got, p) {
			t.Fatalf("size %d: err %v, equal %v", n, err, bytes.Equal(got, p))
		}
	}
}

func TestTruncationTamperWrongKey(t *testing.T) {
	master := secrets.NewKey()
	p := make([]byte, 3*chunkSize+100)
	_, _ = rand.Read(p)
	a := seal(t, p, Keys{Master: master})
	hdrLen := bytes.IndexByte(a[len(Magic):], '\n') + 1 + len(Magic)

	cases := map[string]struct {
		data []byte
		want string
	}{
		"cut mid-chunk":        {a[:len(a)-50], "truncated"},
		"cut at chunk end":     {a[:hdrLen+2*(chunkSize+tagSize)], "truncated"},
		"payload missing":      {a[:hdrLen], "truncated"},
		"flipped payload byte": {flip(a, hdrLen+chunkSize+5), "tampered"},
		"edited header":        {[]byte(strings.Replace(string(a), `"instanceName":"test"`, `"instanceName":"tost"`, 1)), "tampered"},
		"not an export":        {[]byte("PK\x03\x04 a zip"), "not_an_export"},
	}
	for name, c := range cases {
		if _, err := open(c.data, Keys{Master: master}); code(err) != c.want {
			t.Errorf("%s: got %v, want code %s", name, err, c.want)
		}
	}
	_, err := open(a, Keys{Master: secrets.NewKey()})
	if code(err) != "wrong_key" || !strings.Contains(err.Error(), secrets.MasterKeyID(master)) {
		t.Fatalf("wrong key: %v", err)
	}
}

func flip(a []byte, i int) []byte {
	b := append([]byte(nil), a...)
	b[i] ^= 1
	return b
}

func TestPassphraseRecipient(t *testing.T) {
	master := secrets.NewKey()
	p := []byte("payload")
	a := seal(t, p, Keys{Master: master, Passphrase: []byte("correct horse")})
	if got, err := open(a, Keys{Passphrase: []byte("correct horse")}); err != nil || string(got) != "payload" {
		t.Fatalf("passphrase: %q %v", got, err)
	}
	if got, err := open(a, Keys{Master: master}); err != nil || string(got) != "payload" {
		t.Fatalf("master: %q %v", got, err)
	}
	if _, err := open(a, Keys{Passphrase: []byte("wrong")}); code(err) != "wrong_key" || !strings.Contains(err.Error(), "passphrase") {
		t.Fatalf("wrong passphrase: %v", err)
	}
	h, _, _, _ := ReadHeader(bytes.NewReader(a))
	if !h.HasPassphrase() || len(h.KeyIDs()) != 1 || bytes.Contains(a, master) {
		t.Fatal("header recipients wrong, or the master key leaked into the archive")
	}
}
