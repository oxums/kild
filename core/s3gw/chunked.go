package s3gw

import (
	"bufio"
	"bytes"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"hash"
	"hash/crc32"
	"hash/crc64"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// Payload framing and integrity: aws-chunked bodies (AWS docs "Signature
// Calculations for the Authorization Header: Transferring Payload in Multiple
// Chunks" and "...Including Trailing Headers"; MinIO cmd/streaming-signature-v4.go
// and streaming-v4-unsigned.go) and x-amz-checksum-* / Content-MD5 /
// x-amz-content-sha256 verification. Nothing buffers a whole body: hashes run
// as the data streams and a mismatch fails the read at the end, before the
// storage stream is closed, so the component never commits bad data.

// checksumAlgos are the x-amz-checksum-* algorithms S3 defines.
var checksumAlgos = []string{"crc32", "crc32c", "crc64nvme", "sha1", "sha256"}

var (
	crc32cTable    = crc32.MakeTable(crc32.Castagnoli)
	crc64nvmeTable = crc64.MakeTable(0x9a6c9329ac4bc9b5) // NVMe polynomial, reflected
)

func newChecksum(algo string) hash.Hash {
	switch algo {
	case "crc32":
		return crc32.NewIEEE()
	case "crc32c":
		return crc32.New(crc32cTable)
	case "crc64nvme":
		return crc64.New(crc64nvmeTable)
	case "sha1":
		return sha1.New()
	case "sha256":
		return sha256.New()
	}
	return nil
}

var checksumNames = map[string]string{"crc32": "CRC32", "crc32c": "CRC32C", "crc64nvme": "CRC64NVME", "sha1": "SHA1", "sha256": "SHA256"}

func errBadChecksum(algo string) *apiError {
	return errf(http.StatusBadRequest, "BadDigest", "The %s you specified did not match the calculated checksum. Why: the body changed or was cut in transit, or the client computed the checksum over different bytes. Fix: retry the upload.", checksumNames[algo])
}

func errIncompleteBody() *apiError {
	return errf(http.StatusBadRequest, "IncompleteBody", "You did not provide the number of bytes specified by the Content-Length or x-amz-decoded-content-length header. Why: the client stopped sending early or the connection broke. Fix: retry the upload.")
}

func errChunk(format string, a ...any) *apiError {
	return errf(http.StatusBadRequest, "InvalidChunkSizeError", "The aws-chunked body is malformed: "+format+". Fix: use an AWS SDK or minio-go, or send the body unchunked with x-amz-content-sha256: UNSIGNED-PAYLOAD.", a...)
}

// verifyReader counts bytes and checks digests the client declared up front.
type verifyReader struct {
	r    io.Reader
	n    int64
	want int64 // -1: unknown

	sha     hash.Hash
	wantSHA string // hex
	md5     hash.Hash
	wantMD5 []byte
	sum     hash.Hash
	sumAlgo string
	wantSum string // base64
	done    error
}

func (v *verifyReader) Read(p []byte) (int, error) {
	if v.done != nil {
		return 0, v.done
	}
	n, err := v.r.Read(p)
	if n > 0 {
		v.n += int64(n)
		for _, h := range []hash.Hash{v.sha, v.md5, v.sum} {
			if h != nil {
				h.Write(p[:n])
			}
		}
		if v.want >= 0 && v.n > v.want {
			v.done = errIncompleteBody()
			return 0, v.done
		}
	}
	if err == io.EOF {
		err = v.finish()
	}
	if err != nil {
		v.done = err
	}
	return n, err
}

func (v *verifyReader) finish() error {
	if v.want >= 0 && v.n != v.want {
		return errIncompleteBody()
	}
	if v.sha != nil && !strings.EqualFold(hex.EncodeToString(v.sha.Sum(nil)), v.wantSHA) {
		return errf(http.StatusBadRequest, "XAmzContentSHA256Mismatch", "The provided 'x-amz-content-sha256' header does not match what was computed. Why: the body changed in transit or the client hashed different bytes. Fix: retry, or send x-amz-content-sha256: UNSIGNED-PAYLOAD over HTTPS.")
	}
	if v.md5 != nil && subtle.ConstantTimeCompare(v.md5.Sum(nil), v.wantMD5) != 1 {
		return errf(http.StatusBadRequest, "BadDigest", "The Content-MD5 you specified did not match what we received. Why: the body changed or was cut in transit. Fix: retry the upload.")
	}
	if v.sum != nil && base64.StdEncoding.EncodeToString(v.sum.Sum(nil)) != v.wantSum {
		return errBadChecksum(v.sumAlgo)
	}
	return io.EOF
}

// chunkedReader decodes an aws-chunked body, verifying chunk signatures
// (signed modes), the trailer signature and the trailing checksum.
type chunkedReader struct {
	br       *bufio.Reader
	signed   bool
	trailers []string // expected trailer names, lower-case
	maxChunk int64

	key     []byte
	amzDate string
	scope   string
	prevSig string

	sum     hash.Hash // trailing checksum, when trailers name one
	sumAlgo string
	gotSum  string // base64 from the trailer

	inChunk  bool
	left     int64
	chunkSig string
	chunkSHA hash.Hash
	n, want  int64
	err      error
}

func (c *chunkedReader) Read(p []byte) (int, error) {
	if c.err != nil {
		return 0, c.err
	}
	for c.left == 0 {
		if err := c.next(); err != nil {
			c.err = err
			return 0, err
		}
	}
	if int64(len(p)) > c.left {
		p = p[:c.left]
	}
	n, err := c.br.Read(p)
	if n > 0 {
		c.left -= int64(n)
		c.n += int64(n)
		if c.chunkSHA != nil {
			c.chunkSHA.Write(p[:n])
		}
		if c.sum != nil {
			c.sum.Write(p[:n])
		}
		if c.n > c.want {
			c.err = errIncompleteBody()
			return 0, c.err
		}
	}
	if err == io.EOF {
		err = errIncompleteBody()
	}
	if err != nil {
		c.err = err
	}
	return n, err
}

// readLine returns one CRLF-terminated line without the CRLF.
func (c *chunkedReader) readLine() (string, error) {
	line, err := c.br.ReadSlice('\n')
	if err == bufio.ErrBufferFull {
		return "", errChunk("a chunk header or trailer line is longer than %d bytes", c.br.Size())
	}
	if err != nil {
		if err == io.EOF && len(line) == 0 {
			return "", io.EOF
		}
		return "", errIncompleteBody()
	}
	if len(line) < 2 || line[len(line)-2] != '\r' {
		return "", errChunk("a line does not end in CRLF")
	}
	return string(line[:len(line)-2]), nil
}

func (c *chunkedReader) chunkStringToSign(dataSHA string) string {
	return "AWS4-HMAC-SHA256-PAYLOAD\n" + c.amzDate + "\n" + c.scope + "\n" + c.prevSig + "\n" + emptySHA256 + "\n" + dataSHA
}

func (c *chunkedReader) verifyChunk(sig, dataSHA string) error {
	want := signature(c.key, c.chunkStringToSign(dataSHA))
	if subtle.ConstantTimeCompare([]byte(want), []byte(sig)) != 1 {
		return errf(http.StatusForbidden, "SignatureDoesNotMatch", "A chunk signature in the aws-chunked body does not match. Why: the body changed in transit, or the client signed it with a different secret. Fix: check the secret access key and retry.")
	}
	c.prevSig = sig
	return nil
}

// next finishes the current chunk and reads the next chunk header; at the
// final chunk it reads the trailers and returns io.EOF.
func (c *chunkedReader) next() error {
	if c.inChunk {
		var crlf [2]byte
		if _, err := io.ReadFull(c.br, crlf[:]); err != nil {
			return errIncompleteBody()
		}
		if crlf != [2]byte{'\r', '\n'} {
			return errChunk("chunk data is not followed by CRLF (the chunk size is wrong)")
		}
		if c.signed {
			if err := c.verifyChunk(c.chunkSig, hex.EncodeToString(c.chunkSHA.Sum(nil))); err != nil {
				return err
			}
		}
		c.inChunk = false
	}
	line, err := c.readLine()
	if err == io.EOF {
		return errIncompleteBody()
	}
	if err != nil {
		return err
	}
	sizeHex, ext, _ := strings.Cut(line, ";")
	size, perr := strconv.ParseInt(strings.TrimSpace(sizeHex), 16, 64)
	if perr != nil || size < 0 {
		return errChunk("chunk size %q is not hex", sizeHex)
	}
	if size > c.maxChunk {
		return errChunk("a chunk of %d bytes is over the %d-byte limit (setting s3.gateway.max_aws_chunk_bytes)", size, c.maxChunk)
	}
	var sig string
	if c.signed {
		var ok bool
		if sig, ok = strings.CutPrefix(ext, "chunk-signature="); !ok || len(sig) != 64 {
			return errChunk("a chunk header has no chunk-signature")
		}
	}
	if size > 0 {
		c.left, c.chunkSig, c.inChunk = size, sig, true
		if c.signed {
			c.chunkSHA.Reset()
		}
		return nil
	}
	if c.signed {
		if err := c.verifyChunk(sig, emptySHA256); err != nil {
			return err
		}
	}
	if err := c.readTrailers(); err != nil {
		return err
	}
	if c.n != c.want {
		return errIncompleteBody()
	}
	return io.EOF
}

func (c *chunkedReader) readTrailers() error {
	if len(c.trailers) == 0 {
		// The final CRLF; MinIO does not insist on it and neither do we.
		if b, err := c.br.Peek(2); err == nil && string(b) == "\r\n" {
			_, _ = c.br.Discard(2)
		}
		return nil
	}
	// Trailer lines run to the end of the body. AWS SDKs end each with CRLF;
	// minio-go writes "name:value\n" then CRLFs, so lines end in LF with an
	// optional CR, and blank lines are skipped. Each trailer is signed as
	// "name:value\n" (what both write and MinIO verifies).
	var signed bytes.Buffer
	var trailerSig string
	got := map[string]string{}
	for i := 0; ; i++ {
		raw, err := c.br.ReadSlice('\n')
		if err == bufio.ErrBufferFull {
			return errChunk("a trailer line is longer than %d bytes", c.br.Size())
		}
		if err != nil && err != io.EOF {
			return errIncompleteBody()
		}
		if i > 64 {
			return errChunk("too many trailer lines")
		}
		line := strings.TrimRight(string(raw), "\r\n")
		if line == "" {
			if err == io.EOF {
				break
			}
			continue
		}
		name, value, ok := strings.Cut(line, ":")
		if !ok {
			return errChunk("trailer line %q has no colon", line)
		}
		name, value = strings.ToLower(strings.TrimSpace(name)), strings.TrimSpace(value)
		if name == "x-amz-trailer-signature" {
			trailerSig = value
			continue
		}
		signed.WriteString(line)
		signed.WriteByte('\n')
		got[name] = value
	}
	for _, t := range c.trailers {
		if _, ok := got[t]; !ok {
			return errf(http.StatusBadRequest, "MalformedTrailerError", "The request body ended without the %s trailer that x-amz-trailer announced. Fix: use an up-to-date AWS SDK or minio-go, or drop the x-amz-trailer header.", t)
		}
	}
	if c.signed {
		sts := "AWS4-HMAC-SHA256-TRAILER\n" + c.amzDate + "\n" + c.scope + "\n" + c.prevSig + "\n" + sha256Hex(signed.Bytes())
		if subtle.ConstantTimeCompare([]byte(signature(c.key, sts)), []byte(trailerSig)) != 1 {
			return errf(http.StatusForbidden, "SignatureDoesNotMatch", "The trailer signature (x-amz-trailer-signature) of the aws-chunked body does not match. Why: the trailers changed in transit or were signed with another secret. Fix: check the secret access key and retry.")
		}
	}
	if c.sum != nil {
		if base64.StdEncoding.EncodeToString(c.sum.Sum(nil)) != got["x-amz-checksum-"+c.sumAlgo] {
			return errBadChecksum(c.sumAlgo)
		}
		c.gotSum = got["x-amz-checksum-"+c.sumAlgo]
	}
	return nil
}

// payloadReader is what handlers read: the decoded, verified body.
type payloadReader struct {
	io.Reader
	size     int64  // declared decoded size, -1 unknown
	sumAlgo  string // verified x-amz-checksum-* algorithm, if any
	sumValue func() string
	counted  *int64
}

// body builds the payload reader for a request after authentication.
// headerSums: x-amz-checksum-* headers describe this body (PutObject,
// UploadPart, DeleteObjects); on CompleteMultipartUpload they describe the
// whole object and are not checked against the XML.
func (g *Gateway) body(r *http.Request, a *authInfo, headerSums bool) (*payloadReader, error) {
	h := r.Header
	maxChunk := int64(SetMaxChunkBytes.Get(g.cfg, chain))

	// Header-form checksum and trailer-form checksum.
	var sumAlgo, sumValue string
	for _, algo := range checksumAlgos {
		if !headerSums {
			break
		}
		if v := h.Get("x-amz-checksum-" + algo); v != "" {
			if sumAlgo != "" {
				return nil, errf(http.StatusBadRequest, "InvalidRequest", "Expecting a single x-amz-checksum- header; got x-amz-checksum-%s and x-amz-checksum-%s. Fix: send one checksum algorithm.", sumAlgo, algo)
			}
			sumAlgo, sumValue = algo, v
		}
	}
	var trailers []string
	for _, t := range h.Values("x-amz-trailer") {
		for _, name := range strings.Split(t, ",") {
			if name = strings.ToLower(strings.TrimSpace(name)); name != "" {
				trailers = append(trailers, name)
			}
		}
	}
	trailerAlgo := ""
	for _, t := range trailers {
		algo, ok := strings.CutPrefix(t, "x-amz-checksum-")
		if !ok || newChecksum(algo) == nil {
			return nil, errf(http.StatusBadRequest, "InvalidRequest", "The trailer %q is not supported. Why: the gateway verifies x-amz-checksum-crc32, -crc32c, -crc64nvme, -sha1 and -sha256 trailers only. Fix: pick one of those checksum algorithms.", t)
		}
		if trailerAlgo != "" || sumAlgo != "" {
			return nil, errf(http.StatusBadRequest, "InvalidRequest", "Expecting a single x-amz-checksum- header or trailer. Fix: send one checksum algorithm.")
		}
		trailerAlgo = algo
	}

	var md5want []byte
	if v := h.Get("Content-MD5"); v != "" {
		b, err := base64.StdEncoding.DecodeString(v)
		if err != nil || len(b) != md5.Size {
			return nil, errf(http.StatusBadRequest, "InvalidDigest", "The Content-MD5 you specified is not valid: it must be the base64 of the body's 16-byte MD5. Fix: send base64(md5(body)), not hex.")
		}
		md5want = b
	}

	payload := a.payload
	chunked := strings.HasPrefix(payload, "STREAMING-")
	pr := &payloadReader{size: r.ContentLength}
	var src io.Reader = r.Body
	if chunked {
		dl := h.Get("x-amz-decoded-content-length")
		n, err := strconv.ParseInt(dl, 10, 64)
		if err != nil || n < 0 {
			return nil, errf(http.StatusLengthRequired, "MissingContentLength", "An aws-chunked upload must send x-amz-decoded-content-length with the object's size in bytes. Fix: use an AWS SDK or minio-go, which set it.")
		}
		cr := &chunkedReader{br: bufio.NewReaderSize(r.Body, 64<<10), maxChunk: maxChunk, want: n, trailers: trailers}
		switch payload {
		case streamingSigned, streamingSignedTrailer:
			cr.signed, cr.key, cr.amzDate, cr.scope, cr.prevSig, cr.chunkSHA = true, a.signingKey, a.amzDate, a.scope, a.seedSig, sha256.New()
		}
		if payload == streamingSigned && len(trailers) > 0 {
			return nil, errf(http.StatusBadRequest, "InvalidRequest", "x-amz-trailer was sent with %s, which has no trailers. Fix: use %s, or drop x-amz-trailer.", streamingSigned, streamingSignedTrailer)
		}
		if trailerAlgo != "" {
			cr.sum, cr.sumAlgo = newChecksum(trailerAlgo), trailerAlgo
			pr.sumAlgo, pr.sumValue = trailerAlgo, func() string { return cr.gotSum }
		}
		src, pr.size = cr, n
	} else if len(trailers) > 0 {
		return nil, errf(http.StatusBadRequest, "InvalidRequest", "x-amz-trailer needs an aws-chunked body (x-amz-content-sha256: %s or %s). Fix: use an AWS SDK or minio-go, or send the checksum as an x-amz-checksum-* header.", streamingUnsignedTrailer, streamingSignedTrailer)
	}
	v := &verifyReader{r: src, want: pr.size}
	if !chunked && len(payload) == 64 {
		v.sha, v.wantSHA = sha256.New(), payload
	}
	if md5want != nil {
		v.md5, v.wantMD5 = md5.New(), md5want
	}
	if sumAlgo != "" {
		if newChecksum(sumAlgo) == nil {
			return nil, errInvalidArgument("unknown checksum algorithm %s", sumAlgo)
		}
		v.sum, v.sumAlgo, v.wantSum = newChecksum(sumAlgo), sumAlgo, sumValue
		pr.sumAlgo, pr.sumValue = sumAlgo, func() string { return sumValue }
	}
	pr.Reader, pr.counted = v, &v.n
	return pr, nil
}

