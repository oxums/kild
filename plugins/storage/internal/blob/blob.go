// Package blob holds what every storage component (s/local, s/s3, s/r2)
// shares: name and key rules, the contract's error messages, ETag math and
// the adapters between the contract's chunk streams and io.Reader/Writer.
package blob

import (
	"crypto/md5" //nolint:gosec // S3 ETags are MD5 by definition, not a security boundary
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"regexp"
	"strings"
	"unicode/utf8"

	"connectrpc.com/connect"

	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	storagev1 "github.com/lu2000luk/kild/gen/kild/storage/v1"
)

// Limits from the S3 API that the contract adopts.
const (
	MaxKeyBytes    = 1024
	MaxPartNumber  = 10000
	MaxListKeys    = 1000
	MaxDeleteKeys  = 1000
	DefaultMinPart = 5 << 20
)

var bucketPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)

// BucketProblem says what is wrong with a bucket name, or "" when it follows
// S3's rules (3–63 of a-z 0-9 . -, letter or digit at both ends, no "..",
// not an IP address).
func BucketProblem(name string) string {
	switch {
	case !bucketPattern.MatchString(name):
		return "bucket names are 3–63 characters of a-z, 0-9, '.' and '-', starting and ending with a letter or digit"
	case strings.Contains(name, ".."):
		return "bucket names may not contain \"..\""
	case net.ParseIP(name) != nil:
		return "bucket names may not look like an IP address"
	}
	return ""
}

// CheckBucket returns InvalidArgument for a bad bucket name.
func CheckBucket(name string) error {
	if p := BucketProblem(name); p != "" {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("bucket %q: %s", name, p))
	}
	return nil
}

// CheckKey returns InvalidArgument unless key is 1–1024 bytes of UTF-8.
func CheckKey(key string) error {
	if key == "" || len(key) > MaxKeyBytes || !utf8.ValidString(key) {
		return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("object key must be 1–%d bytes of valid UTF-8 (got %d bytes)", MaxKeyBytes, len(key)))
	}
	return nil
}

// ValidateSpec is the bucket-spec check every component starts from.
func ValidateSpec(spec *storagev1.BucketSpec) *componentv1.Diagnostics {
	d := &componentv1.Diagnostics{}
	if spec == nil {
		d.Errors = append(d.Errors, &componentv1.FieldError{Code: "required", Message: "spec is required"})
		return d
	}
	if p := BucketProblem(spec.Bucket); p != "" {
		d.Errors = append(d.Errors, &componentv1.FieldError{Path: "/bucket", Code: "pattern", Message: p})
	}
	return d
}

// The contract's NotFound messages: the prefix tells the gateway which S3 error to answer.

func NoBucket(name string) error {
	return connect.NewError(connect.CodeNotFound, errors.New("bucket: "+name))
}

func NoObject(key string) error {
	return connect.NewError(connect.CodeNotFound, errors.New("object: "+key))
}

func NoUpload(id string) error {
	return connect.NewError(connect.CodeNotFound, errors.New("upload: "+id))
}

// Invalid is an InvalidArgument error.
func Invalid(format string, a ...any) error {
	return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf(format, a...))
}

// BadDigest is the contract's refusal of data that does not match content_md5.
func BadDigest(want, got string) error {
	return Invalid("bad digest: content_md5 is %s but the data received hashes to %s; the upload was discarded. Resend the data, or check the client computes Content-MD5 over the exact bytes it sends", want, got)
}

// ETagMismatch is the if_match refusal.
func ETagMismatch(key, want, have string) error {
	return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("precondition failed: %s has ETag %s, not %s (if_match); it changed since the client read it", key, have, want))
}

// NormETag drops quotes and lowercases an ETag, so client values compare.
func NormETag(s string) string { return strings.ToLower(strings.Trim(strings.TrimSpace(s), `"`)) }

// ListLimit applies the contract's "0 or over the cap: the cap" rule.
func ListLimit(n uint32, ceiling int) int {
	if ceiling <= 0 || ceiling > MaxListKeys {
		ceiling = MaxListKeys
	}
	if n == 0 || int(n) > ceiling {
		return ceiling
	}
	return int(n)
}

// MultipartETag is S3's ETag of a completed multipart upload: the MD5 of the
// concatenated binary part MD5s, then "-<count>".
func MultipartETag(parts []string) (string, error) {
	h := md5.New() //nolint:gosec // S3 ETag
	for _, p := range parts {
		b, err := hex.DecodeString(NormETag(p))
		if err != nil {
			return "", fmt.Errorf("part ETag %q is not hex MD5", p)
		}
		h.Write(b)
	}
	return fmt.Sprintf("%x-%d", h.Sum(nil), len(parts)), nil
}

// ---- streams ----

// Receiver is the part of a connect client stream the readers need.
type Receiver interface {
	Receive() bool
	Err() error
}

// chunkReader turns a stream of chunk messages into an io.Reader.
type chunkReader struct {
	recv  Receiver
	chunk func() []byte
	buf   []byte
	err   error
}

func (r *chunkReader) Read(p []byte) (int, error) {
	for len(r.buf) == 0 {
		if r.err != nil {
			return 0, r.err
		}
		if !r.recv.Receive() {
			r.err = r.recv.Err()
			if r.err == nil {
				r.err = io.EOF
			}
			continue
		}
		r.buf = r.chunk()
	}
	n := copy(p, r.buf)
	r.buf = r.buf[n:]
	return n, nil
}

// PutStream reads a PutObject stream: the header, then a reader over the data.
func PutStream(s *connect.ClientStream[storagev1.PutObjectRequest]) (*storagev1.PutObjectHeader, io.Reader, error) {
	if !s.Receive() {
		return nil, nil, firstErr(s.Err())
	}
	h := s.Msg().GetHeader()
	if h == nil {
		return nil, nil, Invalid("the first PutObject message must carry the header")
	}
	return h, &chunkReader{recv: s, chunk: func() []byte { return s.Msg().GetChunk() }}, nil
}

// PartStream reads an UploadPart stream: the header, then a reader over the data.
func PartStream(s *connect.ClientStream[storagev1.UploadPartRequest]) (*storagev1.UploadPartHeader, io.Reader, error) {
	if !s.Receive() {
		return nil, nil, firstErr(s.Err())
	}
	h := s.Msg().GetHeader()
	if h == nil {
		return nil, nil, Invalid("the first UploadPart message must carry the header")
	}
	return h, &chunkReader{recv: s, chunk: func() []byte { return s.Msg().GetChunk() }}, nil
}

func firstErr(err error) error {
	if err != nil {
		return err
	}
	return Invalid("empty stream: the first message must carry the header")
}

// Send streams r to a GetObject client in chunks of size bytes.
func Send(s *connect.ServerStream[storagev1.GetObjectResponse], r io.Reader, size int) error {
	if size <= 0 {
		size = 1 << 20
	}
	buf := make([]byte, size)
	for {
		n, err := io.ReadFull(r, buf)
		if n > 0 {
			if serr := s.Send(&storagev1.GetObjectResponse{Part: &storagev1.GetObjectResponse_Chunk{Chunk: buf[:n]}}); serr != nil {
				return serr
			}
		}
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// SendInfo sends GetObject's first message.
func SendInfo(s *connect.ServerStream[storagev1.GetObjectResponse], info *storagev1.ObjectInfo) error {
	return s.Send(&storagev1.GetObjectResponse{Part: &storagev1.GetObjectResponse_Info{Info: info}})
}

// Range resolves a GetObject request against an object of size bytes: the
// offset and length to read (the whole object without has_range).
func Range(req *storagev1.GetObjectRequest, size uint64) (start, length uint64, err error) {
	if !req.HasRange {
		return 0, size, nil
	}
	if req.RangeStart >= size {
		return 0, 0, Invalid("range start %d is beyond the object's last byte (size %d bytes)", req.RangeStart, size)
	}
	end := min(req.RangeEnd, size-1)
	if end < req.RangeStart {
		return 0, 0, Invalid("range end %d is before its start %d", req.RangeEnd, req.RangeStart)
	}
	return req.RangeStart, end - req.RangeStart + 1, nil
}
