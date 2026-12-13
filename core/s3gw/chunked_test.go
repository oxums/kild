package s3gw

import (
	"bytes"
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

// chunkSigner builds aws-chunked bodies the way AWS SDKs frame them.
type chunkSigner struct {
	key            []byte
	amzDate, scope string
	prev           string // seed, then each chunk's signature
}

func (s *chunkSigner) sig(data []byte) string {
	sts := "AWS4-HMAC-SHA256-PAYLOAD\n" + s.amzDate + "\n" + s.scope + "\n" + s.prev + "\n" + emptySHA256 + "\n" + sha256Hex(data)
	s.prev = signature(s.key, sts)
	return s.prev
}

// encodeChunked frames data in chunks of size; signer nil: unsigned. trailer
// is "name:value" (empty: none); a signed trailer gets x-amz-trailer-signature.
func encodeChunked(data []byte, size int, s *chunkSigner, trailer string) []byte {
	var b bytes.Buffer
	write := func(c []byte) {
		b.WriteString(strconv.FormatInt(int64(len(c)), 16))
		if s != nil {
			b.WriteString(";chunk-signature=" + s.sig(c))
		}
		b.WriteString("\r\n")
		if len(c) > 0 {
			b.Write(c)
			b.WriteString("\r\n")
		}
	}
	for len(data) > 0 {
		n := min(size, len(data))
		write(data[:n])
		data = data[n:]
	}
	write(nil)
	if trailer != "" {
		b.WriteString(trailer + "\r\n")
		if s != nil {
			sts := "AWS4-HMAC-SHA256-TRAILER\n" + s.amzDate + "\n" + s.scope + "\n" + s.prev + "\n" + sha256Hex([]byte(trailer+"\n"))
			b.WriteString("x-amz-trailer-signature:" + signature(s.key, sts) + "\r\n")
		}
	}
	b.WriteString("\r\n")
	return b.Bytes()
}

func checksumB64(algo string, data []byte) string {
	h := newChecksum(algo)
	h.Write(data)
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

// putChunked sends a chunked PUT. mutate may corrupt the body before sending.
func (e *env) putChunked(key, mode string, data []byte, trailerName, trailerValue string, decodedLen int, mutate func([]byte) []byte) (int, string, http.Header) {
	e.t.Helper()
	now := time.Now()
	// Sign first with a placeholder body so the seed signature is known; the
	// body length must be known up front, so build it twice.
	build := func(s *chunkSigner) []byte {
		trailer := ""
		if trailerName != "" {
			trailer = trailerName + ":" + trailerValue
		}
		return encodeChunked(data, 64<<10, s, trailer)
	}
	signed := mode != streamingUnsignedTrailer
	probe := build(map[bool]*chunkSigner{true: {key: []byte("x")}, false: nil}[signed])
	r := mustReq(e.t, "PUT", e.srv.URL+"/photos/"+key, nil)
	r.ContentLength = int64(len(probe))
	r.Header.Set("Content-Encoding", "aws-chunked")
	r.Header.Set("x-amz-decoded-content-length", strconv.Itoa(decodedLen))
	if trailerName != "" {
		r.Header.Set("x-amz-trailer", trailerName)
	}
	seed, skey, scope := sign(r, rwID, rwSecret, "kild", mode, now)
	var cs *chunkSigner
	if signed {
		cs = &chunkSigner{key: skey, amzDate: now.UTC().Format(amzDateFormat), scope: scope, prev: seed}
	}
	body := build(cs)
	if mutate != nil {
		body = mutate(body)
	}
	r.Body = http.NoBody
	r2 := mustReq(e.t, "PUT", e.srv.URL+"/photos/"+key, body)
	r2.Header = r.Header
	return do(e.t, r2)
}

func TestChunkedVariants(t *testing.T) {
	e := newEnv(t)
	data := randBytes(200<<10 + 17)
	stored := func(key string) bool {
		o := e.store.buckets["kild-photos"][key]
		return o != nil && bytes.Equal(o.data, data)
	}
	ok := []struct{ name, mode, algo string }{
		{"signed", streamingSigned, ""},
		{"unsigned trailer crc32c", streamingUnsignedTrailer, "crc32c"},
		{"unsigned trailer crc64nvme", streamingUnsignedTrailer, "crc64nvme"},
		{"signed trailer sha256", streamingSignedTrailer, "sha256"},
		{"signed trailer crc32", streamingSignedTrailer, "crc32"},
		{"signed trailer sha1", streamingSignedTrailer, "sha1"},
	}
	for _, c := range ok {
		name, val := "", ""
		if c.algo != "" {
			name, val = "x-amz-checksum-"+c.algo, checksumB64(c.algo, data)
		}
		status, body, h := e.putChunked(c.name, c.mode, data, name, val, len(data), nil)
		if status != 200 || !stored(c.name) {
			t.Fatalf("%s: %d %s", c.name, status, body)
		}
		if c.algo != "" && h.Get("x-amz-checksum-"+c.algo) != val {
			t.Fatalf("%s: checksum not echoed: %v", c.name, h)
		}
		if h.Get("ETag") != `"`+md5hex(data)+`"` {
			t.Fatalf("%s: etag %s", c.name, h.Get("ETag"))
		}
	}

	bad := []struct {
		name, mode, trailerName, trailerValue string
		decoded                               int
		mutate                                func([]byte) []byte
		status                                int
		code                                  string
	}{
		{"wrong trailing checksum", streamingUnsignedTrailer, "x-amz-checksum-crc32c", checksumB64("crc32c", []byte("other")), len(data), nil, 400, "BadDigest"},
		{"wrong signed trailing checksum", streamingSignedTrailer, "x-amz-checksum-crc64nvme", checksumB64("crc64nvme", []byte("other")), len(data), nil, 400, "BadDigest"},
		{"tampered trailer signature", streamingSignedTrailer, "x-amz-checksum-crc32", checksumB64("crc32", data), len(data), func(b []byte) []byte {
			i := bytes.Index(b, []byte("x-amz-trailer-signature:")) + 24
			b[i] ^= 1
			return b
		}, 403, "SignatureDoesNotMatch"},
		{"decoded length too big", streamingSigned, "", "", len(data) + 1, nil, 400, "IncompleteBody"},
		{"decoded length too small", streamingSigned, "", "", len(data) - 1, nil, 400, "IncompleteBody"},
		{"truncated body", streamingUnsignedTrailer, "x-amz-checksum-crc32", checksumB64("crc32", data), len(data), func(b []byte) []byte {
			return append(b[:100<<10], bytes.Repeat([]byte{'z'}, len(b)-100<<10)...)
		}, 400, ""},
		{"missing announced trailer", streamingUnsignedTrailer, "x-amz-checksum-crc32", checksumB64("crc32", data), len(data), func(b []byte) []byte {
			i := bytes.Index(b, []byte("x-amz-checksum-crc32:"))
			return append(b[:i], bytes.Repeat([]byte("\r\n"), (len(b)-i)/2+1)[:len(b)-i]...)
		}, 400, "MalformedTrailerError"},
	}
	for _, c := range bad {
		key := "bad-" + strings.ReplaceAll(c.name, " ", "-")
		status, body, _ := e.putChunked(key, c.mode, data, c.trailerName, c.trailerValue, c.decoded, c.mutate)
		if status != c.status || c.code != "" && !strings.Contains(body, "<Code>"+c.code+"</Code>") {
			t.Fatalf("%s: %d %s, want %d %s", c.name, status, body, c.status, c.code)
		}
		if e.store.buckets["kild-photos"][key] != nil {
			t.Fatalf("%s: a bad upload was committed", c.name)
		}
	}

	// A chunk over the limit.
	e.set("s3.gateway.max_aws_chunk_bytes", 8192)
	status, body, _ := e.putChunked("big-chunk", streamingSigned, data, "", "", len(data), nil)
	wantCode(t, status, body, 400, "InvalidChunkSizeError")
}

func TestSinglePayloadIntegrity(t *testing.T) {
	e := newEnv(t)
	data := []byte("integrity matters")
	put := func(key, payload string, hdr map[string]string, body []byte) (int, string) {
		r := mustReq(t, "PUT", e.srv.URL+"/photos/"+key, body)
		for k, v := range hdr {
			r.Header.Set(k, v)
		}
		sign(r, rwID, rwSecret, "kild", payload, time.Now())
		status, rb, _ := do(t, r)
		return status, rb
	}
	if status, body := put("ok", sha256Hex(data), nil, data); status != 200 {
		t.Fatalf("signed payload: %d %s", status, body)
	}
	status, body := put("sha", sha256Hex([]byte("something else")), nil, data)
	wantCode(t, status, body, 400, "XAmzContentSHA256Mismatch")
	status, body = put("crc", unsignedPayload, map[string]string{"x-amz-checksum-crc32": checksumB64("crc32", []byte("x"))}, data)
	wantCode(t, status, body, 400, "BadDigest")
	sum := md5.Sum([]byte("x"))
	status, body = put("md5", unsignedPayload, map[string]string{"Content-MD5": base64.StdEncoding.EncodeToString(sum[:])}, data)
	wantCode(t, status, body, 400, "BadDigest")
	status, body = put("md5hex", unsignedPayload, map[string]string{"Content-MD5": hex.EncodeToString(sum[:])}, data)
	wantCode(t, status, body, 400, "InvalidDigest")
	for _, k := range []string{"sha", "crc", "md5", "md5hex"} {
		if e.store.buckets["kild-photos"][k] != nil {
			t.Fatalf("%s: a bad upload was committed", k)
		}
	}
	if status, body = put("crc-ok", unsignedPayload, map[string]string{"x-amz-checksum-crc64nvme": checksumB64("crc64nvme", data)}, data); status != 200 {
		t.Fatalf("crc64nvme header: %d %s", status, body)
	}

	// DeleteObjects raw, quiet and not quiet; >1000 keys is MalformedXML.
	xmlBody := []byte(`<Delete xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Object><Key>ok</Key></Object><Object><Key>gone</Key></Object><Object><Key>v</Key><VersionId>abc</VersionId></Object></Delete>`)
	r := mustReq(t, "POST", e.srv.URL+"/photos?delete", xmlBody)
	sign(r, rwID, rwSecret, "kild", sha256Hex(xmlBody), time.Now())
	status, body, _ = do(t, r)
	if status != 200 || !strings.Contains(body, "<Deleted><Key>ok</Key></Deleted>") || !strings.Contains(body, "<Deleted><Key>gone</Key></Deleted>") || !strings.Contains(body, "<Code>NoSuchVersion</Code>") {
		t.Fatalf("DeleteObjects: %d %s", status, body)
	}
	quiet := []byte(`<Delete><Quiet>true</Quiet><Object><Key>crc-ok</Key></Object></Delete>`)
	r = mustReq(t, "POST", e.srv.URL+"/photos?delete", quiet)
	sign(r, rwID, rwSecret, "kild", unsignedPayload, time.Now())
	if status, body, _ = do(t, r); status != 200 || strings.Contains(body, "<Deleted>") {
		t.Fatalf("quiet DeleteObjects: %d %s", status, body)
	}
	many := []byte("<Delete>" + strings.Repeat("<Object><Key>k</Key></Object>", 1001) + "</Delete>")
	r = mustReq(t, "POST", e.srv.URL+"/photos?delete", many)
	sign(r, rwID, rwSecret, "kild", unsignedPayload, time.Now())
	status, body, _ = do(t, r)
	wantCode(t, status, body, 400, "MalformedXML")
}
