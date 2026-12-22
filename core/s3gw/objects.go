package s3gw

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/dustin/go-humanize"

	storagev1 "github.com/lu2000luk/kild/gen/kild/storage/v1"
)

const isoMillis = "2006-01-02T15:04:05.000Z"

func msTime(ms int64) time.Time { return time.UnixMilli(ms).UTC() }

func quote(etag string) string { return `"` + etag + `"` }

func unquote(etag string) string { return strings.Trim(strings.TrimSpace(etag), `"`) }

// ---- headers ----

// objectHeaders reads what a writer sets: system headers and x-amz-meta-*.
func (q *req) objectHeaders() (*storagev1.ObjectHeaders, error) {
	h := q.r.Header
	if h.Get("x-amz-server-side-encryption-customer-algorithm") != "" || h.Get("x-amz-server-side-encryption") == "aws:kms" {
		return nil, errNotImplemented("server-side encryption with customer or KMS keys", "Why: storage components encrypt at rest on their own; the gateway cannot hold your keys.")
	}
	var enc []string
	for _, e := range strings.Split(h.Get("Content-Encoding"), ",") {
		if e = strings.TrimSpace(e); e != "" && !strings.EqualFold(e, "aws-chunked") {
			enc = append(enc, e)
		}
	}
	oh := &storagev1.ObjectHeaders{
		ContentType:        h.Get("Content-Type"),
		CacheControl:       h.Get("Cache-Control"),
		ContentDisposition: h.Get("Content-Disposition"),
		ContentEncoding:    strings.Join(enc, ","),
		ContentLanguage:    h.Get("Content-Language"),
	}
	size := 0
	for k, v := range h {
		name, ok := strings.CutPrefix(strings.ToLower(k), "x-amz-meta-")
		if !ok || name == "" {
			continue
		}
		if oh.Metadata == nil {
			oh.Metadata = map[string]string{}
		}
		val := strings.Join(v, ",")
		oh.Metadata[name] = val
		size += len(name) + len(val)
	}
	if limit := SetMaxMetadataBytes.Get(q.g.cfg, chain); size > limit {
		return nil, errf(http.StatusBadRequest, "MetadataTooLarge", "Your metadata headers exceed the maximum allowed metadata size: %d bytes of x-amz-meta-* over the %d-byte limit. Fix: store less metadata (or keep it in the object), or raise setting s3.gateway.max_metadata_bytes.", size, limit)
	}
	return oh, nil
}

// writeObjectHeaders writes an object's headers on a GET/HEAD response.
func writeObjectHeaders(h http.Header, o *storagev1.ObjectInfo) {
	ct := o.GetContentType()
	if ct == "" {
		ct = "binary/octet-stream"
	}
	h.Set("Content-Type", ct)
	h.Set("ETag", quote(o.GetEtag()))
	h.Set("Last-Modified", msTime(o.GetLastModifiedMs()).Format(http.TimeFormat))
	h.Set("Accept-Ranges", "bytes")
	for k, v := range map[string]string{"Cache-Control": o.GetCacheControl(), "Content-Disposition": o.GetContentDisposition(),
		"Content-Encoding": o.GetContentEncoding(), "Content-Language": o.GetContentLanguage()} {
		if v != "" {
			h.Set(k, v)
		}
	}
	for k, v := range o.GetMetadata() {
		h.Set("x-amz-meta-"+k, v)
	}
}

var responseOverrides = map[string]string{
	"response-content-type": "Content-Type", "response-content-language": "Content-Language", "response-expires": "Expires",
	"response-cache-control": "Cache-Control", "response-content-disposition": "Content-Disposition", "response-content-encoding": "Content-Encoding",
}

// ---- conditionals (RFC 7232 section 6 precedence, as S3 applies it) ----

func etagMatch(list, etag string) bool {
	for _, t := range strings.Split(list, ",") {
		t = unquote(strings.TrimPrefix(strings.TrimSpace(t), "W/"))
		if t == "*" || t == etag {
			return true
		}
	}
	return false
}

// conditions returns 0 when the request may proceed, else 304 or 412.
// prefix is "" for If-* and "x-amz-copy-source-" for copy-source conditionals.
func conditions(h http.Header, prefix, etag string, mod, now time.Time) int {
	mod = mod.Truncate(time.Second)
	if v := h.Get(prefix + "If-Match"); v != "" {
		if !etagMatch(v, etag) {
			return http.StatusPreconditionFailed
		}
	} else if v := h.Get(prefix + "If-Unmodified-Since"); v != "" {
		if t, err := http.ParseTime(v); err == nil && mod.After(t) {
			return http.StatusPreconditionFailed
		}
	}
	if v := h.Get(prefix + "If-None-Match"); v != "" {
		if etagMatch(v, etag) {
			return http.StatusNotModified
		}
	} else if v := h.Get(prefix + "If-Modified-Since"); v != "" {
		if t, err := http.ParseTime(v); err == nil && !t.After(now) && !mod.After(t) {
			return http.StatusNotModified
		}
	}
	return 0
}

func errPrecondition() *apiError {
	return errf(http.StatusPreconditionFailed, "PreconditionFailed", "At least one of the preconditions you specified did not hold. Why: the object's ETag or modification time does not satisfy the If-* headers. Fix: fetch the current ETag (HeadObject) and retry with it.")
}

// ---- ranges ----

// parseRange reads a Range header against size. ok=false: serve the whole
// object (no header, or one S3 ignores). err: unsatisfiable (416).
func parseRange(v string, size uint64) (start, end uint64, ok bool, err error) {
	spec, found := strings.CutPrefix(strings.TrimSpace(v), "bytes=")
	if !found || strings.Contains(spec, ",") {
		return 0, 0, false, nil
	}
	a, b, found := strings.Cut(strings.TrimSpace(spec), "-")
	if !found {
		return 0, 0, false, nil
	}
	unsat := func() error {
		e := errf(http.StatusRequestedRangeNotSatisfiable, "InvalidRange", "The requested range is not satisfiable: %s of an object of %d bytes. Fix: request a range that starts before the end of the object.", v, size)
		e.header = map[string]string{"Content-Range": "bytes */" + strconv.FormatUint(size, 10)}
		return e
	}
	if a == "" {
		n, perr := strconv.ParseUint(b, 10, 64)
		if perr != nil {
			return 0, 0, false, nil
		}
		if n == 0 || size == 0 {
			return 0, 0, false, unsat()
		}
		return size - min(n, size), size - 1, true, nil
	}
	s, perr := strconv.ParseUint(a, 10, 64)
	if perr != nil {
		return 0, 0, false, nil
	}
	e := uint64(1<<64 - 1)
	if b != "" {
		if e, perr = strconv.ParseUint(b, 10, 64); perr != nil || e < s {
			return 0, 0, false, nil
		}
	}
	if s >= size {
		return 0, 0, false, unsat()
	}
	return s, min(e, size-1), true, nil
}

// ---- streaming ----

// sendBody streams body in chunk-sized messages. bodyErr is the body's
// failure (io.EOF excluded); sendErr is the stream's.
func sendBody(body io.Reader, chunk int, send func([]byte) error) (bodyErr, sendErr error) {
	buf := make([]byte, chunk)
	for {
		n, err := Fill(body, buf)
		if err != nil && err != io.EOF {
			return err, nil // the bytes that came with a failed read are never sent
		}
		if n > 0 {
			if serr := send(buf[:n]); serr != nil {
				return nil, serr
			}
		}
		if err == io.EOF {
			return nil, nil
		}
	}
}

// Fill reads until buf is full or the reader fails. Unlike io.ReadFull it
// never turns a reader's error into io.ErrUnexpectedEOF-as-success: a body
// without a length that breaks off ends with that error too.
func Fill(r io.Reader, buf []byte) (int, error) {
	n := 0
	for n < len(buf) {
		m, err := r.Read(buf[n:])
		n += m
		if err != nil {
			return n, err
		}
	}
	return n, nil
}

func (q *req) chunkBytes() int { return SetStreamChunkBytes.Get(q.g.cfg, chain) }

// putStream sends header then body on a client stream and returns the response.
func putStream[Req, Res any](ctx context.Context, cancel context.CancelFunc, st *connect.ClientStreamForClient[Req, Res], head *Req, mk func([]byte) *Req, body io.Reader, chunk int) (*Res, error) {
	var bodyErr, sendErr error
	if sendErr = st.Send(head); sendErr == nil {
		bodyErr, sendErr = sendBody(body, chunk, func(b []byte) error { return st.Send(mk(b)) })
	}
	if bodyErr != nil {
		// Abort without closing the request: closing would send end-of-stream,
		// which a component may read as "commit" before the reset arrives.
		cancel()
		return nil, bodyErr
	}
	resp, err := st.CloseAndReceive()
	if err != nil {
		return nil, err
	}
	if sendErr != nil {
		return nil, sendErr
	}
	return resp.Msg, nil
}

// objectReader reads data chunks from a GetObject stream whose info message
// was already received.
type objectReader struct {
	st  *connect.ServerStreamForClient[storagev1.GetObjectResponse]
	buf []byte
}

func (o *objectReader) Read(p []byte) (int, error) {
	for len(o.buf) == 0 {
		if !o.st.Receive() {
			if err := o.st.Err(); err != nil {
				return 0, err
			}
			return 0, io.EOF
		}
		o.buf = o.st.Msg().GetChunk()
	}
	n := copy(p, o.buf)
	o.buf = o.buf[n:]
	return n, nil
}

// openObject starts a GetObject stream and returns its info message.
func (q *req) openObject(ctx context.Context, b *Bucket, key string, ranged bool, start, end uint64, ifMatch string) (*storagev1.ObjectInfo, *objectReader, error) {
	st, err := b.Storage.GetObject(ctx, connect.NewRequest(&storagev1.GetObjectRequest{
		Bucket: b.Backend, Key: key, HasRange: ranged, RangeStart: start, RangeEnd: end, IfMatch: ifMatch}))
	if err != nil {
		return nil, nil, err
	}
	if !st.Receive() {
		err := st.Err()
		_ = st.Close()
		if err == nil {
			err = errors.New("storage component closed the GetObject stream without the object's info")
		}
		return nil, nil, err
	}
	info := st.Msg().GetInfo()
	if info == nil {
		_ = st.Close()
		return nil, nil, errors.New("storage component's GetObject stream did not start with the object's info")
	}
	return info, &objectReader{st: st}, nil
}

func (q *req) head(key string) (*storagev1.ObjectInfo, error) {
	resp, err := q.b.Storage.HeadObject(q.ctx, connect.NewRequest(&storagev1.HeadObjectRequest{Bucket: q.b.Backend, Key: key}))
	if err != nil {
		return nil, err
	}
	return resp.Msg.GetObject(), nil
}

// ---- size limits and quota ----

func (q *req) checkSize(size int64) error {
	if limit := int64(SetMaxObjectBytes.Get(q.g.cfg, chain)); size > limit {
		return errf(http.StatusBadRequest, "EntityTooLarge", "Your proposed upload exceeds the maximum allowed size: %s (%d bytes) is over the %s limit. Fix: upload it in parts (multipart upload, which every SDK does automatically for large files), or raise setting s3.gateway.max_object_bytes.",
			humanize.IBytes(uint64(size)), size, humanize.IBytes(uint64(limit)))
	}
	if q.b.MaxBytes <= 0 || size <= 0 {
		return nil
	}
	used, err := q.g.res.Usage(q.ctx, q.b)
	if err != nil {
		q.g.log.Warn("s3 usage lookup failed; allowing the write", "id", q.id, "bucket", q.b.Name, "err", err)
		return nil
	}
	if used+size > q.b.MaxBytes {
		return errf(http.StatusForbidden, "QuotaExceeded", "Bucket %q is full: it holds %s and this upload adds %s, over its %s limit. Fix: delete objects you no longer need, or raise the limit in the bucket's Settings → Max size (the default for new buckets is setting s3.buckets.default_max_bytes).",
			q.b.Name, humanize.IBytes(uint64(max(used, 0))), humanize.IBytes(uint64(size)), humanize.IBytes(uint64(q.b.MaxBytes)))
	}
	return nil
}

func (q *req) checkKey() error {
	if len(q.key) > 1024 {
		return errf(http.StatusBadRequest, "KeyTooLongError", "Your key is too long: %d bytes, S3 allows 1024. Fix: use a shorter key.", len(q.key))
	}
	return nil
}

func (q *req) contentMD5Hex() string {
	b, err := base64.StdEncoding.DecodeString(q.r.Header.Get("Content-MD5"))
	if err != nil || len(b) != 16 {
		return ""
	}
	return hex.EncodeToString(b)
}

// ---- GetObject / HeadObject ----

func (q *req) getObject(head bool) error {
	r, h := q.r, q.w.Header()
	qs := r.URL.Query()
	if v := qs.Get("versionId"); v != "" && v != "null" {
		return errf(http.StatusNotFound, "NoSuchVersion", "The specified version does not exist: %q. Why: Kild buckets are unversioned; the only version is \"null\". Fix: drop versionId.", v)
	}
	if pn := qs.Get("partNumber"); pn != "" && pn != "1" {
		return errf(http.StatusRequestedRangeNotSatisfiable, "InvalidPartNumber", "The requested partNumber is not satisfiable: the gateway serves objects as one part. Fix: use Range requests instead of partNumber.")
	}
	overrides := map[string]string{}
	for p, hdr := range responseOverrides {
		if v := qs.Get(p); v != "" {
			overrides[hdr] = v
		}
	}
	if len(overrides) > 0 && q.auth.key == nil {
		return errf(http.StatusBadRequest, "InvalidRequest", "Request specific response headers cannot be used for anonymous GET requests. Fix: presign the URL with a bucket key.")
	}
	now := q.g.now()
	rangeHdr := r.Header.Get("Range")
	var info *storagev1.ObjectInfo
	var body *objectReader
	var start, end uint64
	var ranged bool
	if head || rangeHdr != "" {
		var err error
		if info, err = q.head(q.key); err != nil {
			return err
		}
		if c := conditions(r.Header, "", info.GetEtag(), msTime(info.GetLastModifiedMs()), now); c != 0 {
			return q.notModified(c, info)
		}
		if start, end, ranged, err = parseRange(rangeHdr, info.GetSize()); err != nil {
			return err
		}
		if !head {
			ctx, cancel := context.WithCancel(q.ctx)
			defer cancel()
			if info, body, err = q.openObject(ctx, q.b, q.key, ranged, start, end, info.GetEtag()); err != nil {
				return err
			}
		}
	} else {
		ctx, cancel := context.WithCancel(q.ctx)
		defer cancel()
		var err error
		if info, body, err = q.openObject(ctx, q.b, q.key, false, 0, 0, ""); err != nil {
			return err
		}
		if c := conditions(r.Header, "", info.GetEtag(), msTime(info.GetLastModifiedMs()), now); c != 0 {
			return q.notModified(c, info)
		}
	}
	writeObjectHeaders(h, info)
	for k, v := range overrides {
		h.Set(k, v)
	}
	length := info.GetSize()
	status := http.StatusOK
	if ranged {
		length = end - start + 1
		status = http.StatusPartialContent
		h.Set("Content-Range", "bytes "+strconv.FormatUint(start, 10)+"-"+strconv.FormatUint(end, 10)+"/"+strconv.FormatUint(info.GetSize(), 10))
	}
	h.Set("Content-Length", strconv.FormatUint(length, 10))
	q.w.WriteHeader(status)
	if head {
		return nil
	}
	defer func() { _ = body.st.Close() }()
	buf := make([]byte, q.chunkBytes())
	n, err := io.CopyBuffer(struct{ io.Writer }{q.w}, body, buf)
	q.out = n
	if err != nil {
		// Headers are sent: the short body (against Content-Length) tells the client.
		q.g.log.Warn("s3 GetObject stream broke", "id", q.id, "bucket", q.bucket, "key", q.key, "sent", n, "err", err)
	}
	return nil
}

func (q *req) notModified(code int, info *storagev1.ObjectInfo) error {
	if code == http.StatusPreconditionFailed {
		return errPrecondition()
	}
	h := q.w.Header()
	h.Set("ETag", quote(info.GetEtag()))
	h.Set("Last-Modified", msTime(info.GetLastModifiedMs()).Format(http.TimeFormat))
	q.w.WriteHeader(http.StatusNotModified)
	return nil
}

// ---- PutObject ----

// conditionalWrite applies If-Match / If-None-Match on writes. shortcut: a
// HeadObject check, not atomic (the contract has no conditional put); a
// racing writer can slip in between. Upgrade when kild.storage.v1 gains one.
func (q *req) conditionalWrite() error {
	im, inm := q.r.Header.Get("If-Match"), q.r.Header.Get("If-None-Match")
	if im == "" && inm == "" {
		return nil
	}
	info, err := q.head(q.key)
	if connect.CodeOf(err) == connect.CodeNotFound {
		if im != "" {
			return errf(http.StatusNotFound, "NoSuchKey", "The specified key does not exist, so If-Match cannot hold. Fix: drop If-Match to create it.")
		}
		return nil
	}
	if err != nil {
		return err
	}
	if im != "" && !etagMatch(im, info.GetEtag()) || inm != "" && etagMatch(inm, info.GetEtag()) {
		return errPrecondition()
	}
	return nil
}

func errMissingLength() *apiError {
	return errf(http.StatusLengthRequired, "MissingContentLength", "You must provide the Content-Length HTTP header. Why: the gateway checks size limits and quota before storing. Fix: send Content-Length (or use an SDK, which does).")
}

func (q *req) putObject() error {
	if err := q.checkKey(); err != nil {
		return err
	}
	oh, err := q.objectHeaders()
	if err != nil {
		return err
	}
	if err := q.conditionalWrite(); err != nil {
		return err
	}
	body, err := q.g.body(q.r, q.auth, true)
	if err != nil {
		return err
	}
	if body.size < 0 {
		return errMissingLength()
	}
	if err := q.checkSize(body.size); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(q.ctx)
	defer cancel()
	resp, err := putStream(ctx, cancel, q.b.Storage.PutObject(ctx),
		&storagev1.PutObjectRequest{Part: &storagev1.PutObjectRequest_Header{Header: &storagev1.PutObjectHeader{
			Bucket: q.b.Backend, Key: q.key, Headers: oh, Size: body.size, ContentMd5: q.contentMD5Hex()}}},
		func(b []byte) *storagev1.PutObjectRequest {
			return &storagev1.PutObjectRequest{Part: &storagev1.PutObjectRequest_Chunk{Chunk: b}}
		}, body, q.chunkBytes())
	q.in = *body.counted
	if err != nil {
		return err
	}
	q.w.Header().Set("ETag", quote(resp.GetObject().GetEtag()))
	q.echoChecksum(body)
	q.w.WriteHeader(http.StatusOK)
	return nil
}

func (q *req) echoChecksum(body *payloadReader) {
	if body.sumAlgo != "" {
		q.w.Header().Set("x-amz-checksum-"+body.sumAlgo, body.sumValue())
	}
}

// ---- CopyObject ----

// copySource parses x-amz-copy-source: "/bucket/key" or "bucket/key",
// URL-encoded, with an optional ?versionId.
func (q *req) copySource() (bucket, key string, err error) {
	raw := q.r.Header.Get("x-amz-copy-source")
	path, query, _ := strings.Cut(raw, "?")
	if query != "" {
		vals, _ := url.ParseQuery(query)
		if v := vals.Get("versionId"); v != "" && v != "null" {
			return "", "", errf(http.StatusBadRequest, "InvalidArgument", "x-amz-copy-source names versionId %q. Why: Kild buckets are unversioned; the only version is \"null\". Fix: drop ?versionId from x-amz-copy-source.", v)
		}
	}
	dec, perr := url.PathUnescape(path)
	if perr != nil {
		return "", "", errInvalidArgument("x-amz-copy-source %q is not valid URL encoding: %v. Fix: send /<bucket>/<url-encoded key>.", raw, perr)
	}
	bucket, key, _ = strings.Cut(strings.TrimPrefix(dec, "/"), "/")
	if bucket == "" || key == "" {
		return "", "", errInvalidArgument("Copy Source must mention the source bucket and key: sourcebucket/sourcekey; got %q.", raw)
	}
	if k := q.auth.key; k != nil && bucket != k.Bucket {
		return "", "", errAccessDenied("Access Denied: this key belongs to bucket %q and cannot read the copy source in bucket %q. Fix: copy within %q, or download and upload with a key for each bucket.", k.Bucket, bucket, k.Bucket)
	}
	return bucket, key, nil
}

func (q *req) copySourceInfo(srcKey string) (*storagev1.ObjectInfo, error) {
	info, err := q.head(srcKey)
	if connect.CodeOf(err) == connect.CodeNotFound {
		return nil, errf(http.StatusNotFound, "NoSuchKey", "The copy source does not exist: %q. Fix: check x-amz-copy-source.", srcKey)
	}
	if err != nil {
		return nil, err
	}
	if conditions(q.r.Header, "x-amz-copy-source-", info.GetEtag(), msTime(info.GetLastModifiedMs()), q.g.now()) != 0 {
		return nil, errPrecondition()
	}
	return info, nil
}

type copyResultXML struct {
	XMLName      xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ CopyObjectResult"`
	LastModified string   `xml:"LastModified"`
	ETag         string   `xml:"ETag"`
}

func (q *req) copyObject() error {
	if err := q.checkKey(); err != nil {
		return err
	}
	_, srcKey, err := q.copySource()
	if err != nil {
		return err
	}
	directive := strings.ToUpper(q.r.Header.Get("x-amz-metadata-directive"))
	if directive != "" && directive != "COPY" && directive != "REPLACE" {
		return errInvalidArgument("Unknown metadata directive %q. Fix: use COPY or REPLACE.", directive)
	}
	if srcKey == q.key && directive != "REPLACE" {
		return errf(http.StatusBadRequest, "InvalidRequest", "This copy request is illegal because it is trying to copy an object to itself without changing the object's metadata, storage class, website redirect location or encryption attributes. Fix: send x-amz-metadata-directive: REPLACE with the new metadata.")
	}
	var oh *storagev1.ObjectHeaders
	if directive == "REPLACE" {
		if oh, err = q.objectHeaders(); err != nil {
			return err
		}
	}
	info, err := q.copySourceInfo(srcKey)
	if err != nil {
		return err
	}
	if err := q.checkSize(int64(info.GetSize())); err != nil {
		return err
	}
	resp, err := q.b.Storage.CopyObject(q.ctx, connect.NewRequest(&storagev1.CopyObjectRequest{
		SrcBucket: q.b.Backend, SrcKey: srcKey, DstBucket: q.b.Backend, DstKey: q.key,
		ReplaceHeaders: directive == "REPLACE", Headers: oh, IfMatch: info.GetEtag()}))
	if err != nil {
		return err
	}
	o := resp.Msg.GetObject()
	q.writeXML(http.StatusOK, copyResultXML{LastModified: msTime(o.GetLastModifiedMs()).Format(isoMillis), ETag: quote(o.GetEtag())})
	return nil
}

// ---- DeleteObject(s) ----

func (q *req) deleteObject() error {
	if _, err := q.b.Storage.DeleteObject(q.ctx, connect.NewRequest(&storagev1.DeleteObjectRequest{Bucket: q.b.Backend, Key: q.key})); err != nil {
		return err
	}
	q.w.WriteHeader(http.StatusNoContent)
	return nil
}

type deleteXML struct {
	Quiet   bool `xml:"Quiet"`
	Objects []struct {
		Key       string `xml:"Key"`
		VersionID string `xml:"VersionId"`
	} `xml:"Object"`
}

type deletedXML struct {
	Key string `xml:"Key"`
}

type deleteErrorXML struct {
	Key     string `xml:"Key"`
	Code    string `xml:"Code"`
	Message string `xml:"Message"`
}

type deleteResultXML struct {
	XMLName xml.Name         `xml:"http://s3.amazonaws.com/doc/2006-03-01/ DeleteResult"`
	Deleted []deletedXML     `xml:"Deleted"`
	Errors  []deleteErrorXML `xml:"Error"`
}

func errMalformedXML(why string) *apiError {
	return errf(http.StatusBadRequest, "MalformedXML", "The XML you provided was not well-formed or did not validate against our published schema: %s.", why)
}

// readXML decodes a small XML request body.
func (q *req) readXML(v any) error {
	body, err := q.g.body(q.r, q.auth, q.op != "CompleteMultipartUpload")
	if err != nil {
		return err
	}
	limit := int64(SetMaxXMLBytes.Get(q.g.cfg, chain))
	data, err := io.ReadAll(io.LimitReader(body, limit+1))
	q.in = *body.counted
	if err != nil {
		return err
	}
	if int64(len(data)) > limit {
		return errMalformedXML("the body is over the " + humanize.IBytes(uint64(limit)) + " limit (setting s3.gateway.max_xml_bytes)")
	}
	if err := xml.Unmarshal(data, v); err != nil {
		return errMalformedXML(err.Error())
	}
	return nil
}

func (q *req) deleteObjects() error {
	var d deleteXML
	if err := q.readXML(&d); err != nil {
		return err
	}
	if len(d.Objects) == 0 || len(d.Objects) > 1000 {
		return errMalformedXML("a Delete request names 1 to 1000 objects; this one names " + strconv.Itoa(len(d.Objects)))
	}
	var out deleteResultXML
	keys := make([]string, 0, len(d.Objects))
	for _, o := range d.Objects {
		switch {
		case o.VersionID != "" && o.VersionID != "null":
			out.Errors = append(out.Errors, deleteErrorXML{Key: o.Key, Code: "NoSuchVersion", Message: "Kild buckets are unversioned; drop VersionId."})
		case o.Key == "" || len(o.Key) > 1024:
			out.Errors = append(out.Errors, deleteErrorXML{Key: o.Key, Code: "InvalidArgument", Message: "Keys are 1 to 1024 bytes."})
		default:
			keys = append(keys, o.Key)
		}
	}
	if len(keys) > 0 {
		resp, err := q.b.Storage.DeleteObjects(q.ctx, connect.NewRequest(&storagev1.DeleteObjectsRequest{Bucket: q.b.Backend, Keys: keys}))
		if err != nil {
			return err
		}
		for _, r := range resp.Msg.GetResults() {
			if r.GetError() != "" {
				out.Errors = append(out.Errors, deleteErrorXML{Key: r.GetKey(), Code: "InternalError", Message: r.GetError()})
			} else if !d.Quiet {
				out.Deleted = append(out.Deleted, deletedXML{Key: r.GetKey()})
			}
		}
	}
	q.writeXML(http.StatusOK, out)
	return nil
}
