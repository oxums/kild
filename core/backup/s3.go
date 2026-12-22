package backup

// S3-compatible destination (AWS S3, MinIO, R2, B2, Wasabi…), standard
// library only. References:
//   - SigV4: https://docs.aws.amazon.com/AmazonS3/latest/API/sig-v4-header-based-auth.html
//     and https://docs.aws.amazon.com/IAM/latest/UserGuide/create-signed-request.html
//   - Multipart limits (5 MiB–5 GiB parts, last part any size, 10,000 parts):
//     https://docs.aws.amazon.com/AmazonS3/latest/userguide/qfacts.html
//   - ListObjectsV2: https://docs.aws.amazon.com/AmazonS3/latest/API/API_ListObjectsV2.html
//   - Error codes: https://docs.aws.amazon.com/AmazonS3/latest/API/ErrorResponses.html
//
// Every upload body is read into a bounded buffer (at most one part) so it is
// replayable for retries and its SHA-256 can be signed; the whole object is
// never held in memory: at most MaxParallel part buffers exist at once.

import (
	"bytes"
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Defaults for S3 destinations. The server overrides them from its settings
// at startup; a destination's JSON config overrides them per destination.
var (
	// defaultS3PartSize is the multipart part size, and the largest object
	// sent in a single PUT. S3 needs at least 5 MiB (except the last part).
	// defaultS3MaxParallel bounds parts uploaded at once (and so the part
	// buffers held in memory: MaxParallel × PartSize).
	defaultS3PartSize, defaultS3MaxParallel atomic.Int64
	// DefaultS3RequestTimeout is how long to wait for the server's response
	// headers on one request (bodies may stream for longer).
	DefaultS3RequestTimeout = 60 * time.Second
	// DefaultS3DialTimeout bounds opening a connection to the endpoint.
	DefaultS3DialTimeout = 10 * time.Second
	// DefaultS3Retries is how many times a retryable request (503 SlowDown,
	// network errors on idempotent requests) is tried again.
	DefaultS3Retries = 4
	// DefaultS3RetryBase is the first retry delay; it doubles each attempt
	// (with jitter).
	DefaultS3RetryBase = 300 * time.Millisecond
)

const (
	s3MinPartSize  = 5 << 20
	s3MaxPartSize  = 5 << 30
	s3MaxParts     = 10000
	s3EmptySHA256  = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	s3TimeFormat   = "20060102T150405Z"
	s3ErrBodyLimit = 64 << 10
)

// s3Config is the destination's JSON config.
type s3Config struct {
	Endpoint        string `json:"endpoint"`
	Region          string `json:"region"`
	Bucket          string `json:"bucket"`
	Prefix          string `json:"prefix"`
	AccessKeyID     string `json:"accessKeyId"`
	SecretAccessKey string `json:"secretAccessKey"`
	SessionToken    string `json:"sessionToken"`
	// PathStyle: "auto" (default), "on" (https://host/bucket/key) or "off"
	// (https://bucket.host/key). Auto picks virtual-host style only for AWS
	// endpoints (*.amazonaws.com[.cn]) with a DNS-safe bucket name without
	// dots (dots break the TLS wildcard certificate); every other endpoint
	// (MinIO, IPs, localhost, custom domains) gets path style, which all
	// S3-compatible servers accept.
	PathStyle             string `json:"pathStyle"`
	TLSSkipVerify         bool   `json:"tlsSkipVerify"`
	PartSizeBytes         int64  `json:"partSizeBytes"`
	MaxParallel           int    `json:"maxParallel"`
	RequestTimeoutSeconds int    `json:"requestTimeoutSeconds"`
}

type s3Dest struct {
	endpoint    *url.URL
	region      string
	bucket      string
	prefix      string
	accessKey   string
	secret      string
	token       string
	virtual     bool
	partSize    int64
	maxParallel int
	retries     int
	retryBase   time.Duration
	client      *http.Client
	now         func() time.Time
}

func init() { RegisterKind(KindS3, openS3) }

var dnsBucket = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,61}[a-z0-9]$`)

func openS3(_ context.Context, _ OpenEnv, raw json.RawMessage) (Destination, error) {
	var c s3Config
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, problemf("s3_config", "The S3 destination's config is not valid JSON", err.Error(),
			`Fix the config, e.g. {"endpoint":"https://s3.amazonaws.com","region":"us-east-1","bucket":"my-backups","accessKeyId":"…","secretAccessKey":"…"}.`, err)
	}
	cfgErr := func(why, fix string) error {
		return problemf("s3_config", "The S3 destination is not configured correctly", why, fix, nil)
	}
	if c.Region == "" {
		c.Region = "us-east-1"
	}
	if c.Endpoint == "" {
		c.Endpoint = "https://s3." + c.Region + ".amazonaws.com"
	}
	u, err := url.Parse(c.Endpoint)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, cfgErr(fmt.Sprintf("The endpoint %q is not an http(s) URL.", c.Endpoint),
			`Set "endpoint" to the S3 server's base URL, e.g. https://s3.amazonaws.com or http://minio.local:9000.`)
	}
	u.RawQuery, u.Fragment, u.RawPath = "", "", ""
	if c.Bucket == "" {
		return nil, cfgErr("No bucket is set.", `Set "bucket" to the bucket that should hold the backups.`)
	}
	if c.AccessKeyID == "" || c.SecretAccessKey == "" {
		return nil, cfgErr("The access key id or secret access key is empty.",
			`Set "accessKeyId" and "secretAccessKey" to a key pair allowed to s3:PutObject, s3:GetObject, s3:ListBucket and s3:DeleteObject on the bucket.`)
	}
	prefix, err := normPrefix(c.Prefix)
	if err != nil {
		return nil, cfgErr(fmt.Sprintf("The prefix %q is not a clean key path.", c.Prefix),
			`Use a prefix like "kild-backups/" (no "..", "." or empty segments).`)
	}
	d := &s3Dest{
		endpoint: u, region: c.Region, bucket: c.Bucket, prefix: prefix,
		accessKey: c.AccessKeyID, secret: c.SecretAccessKey, token: c.SessionToken,
		partSize: cmp.Or(defaultS3PartSize.Load(), 16<<20), maxParallel: int(cmp.Or(defaultS3MaxParallel.Load(), 4)),
		retries: DefaultS3Retries, retryBase: DefaultS3RetryBase, now: time.Now,
	}
	if c.PartSizeBytes > 0 {
		d.partSize = c.PartSizeBytes
	}
	if d.partSize < s3MinPartSize || d.partSize > s3MaxPartSize {
		return nil, cfgErr(fmt.Sprintf("The part size %d bytes is outside S3's limits (5 MiB to 5 GiB).", d.partSize),
			`Set "partSizeBytes" between 5242880 and 5368709120, or 0 for the default.`)
	}
	if c.MaxParallel > 0 {
		d.maxParallel = c.MaxParallel
	}
	d.maxParallel = max(d.maxParallel, 1)
	switch c.PathStyle {
	case "", "auto":
		h := strings.ToLower(u.Hostname())
		d.virtual = (strings.HasSuffix(h, ".amazonaws.com") || strings.HasSuffix(h, ".amazonaws.com.cn")) && dnsBucket.MatchString(c.Bucket)
	case "on":
	case "off":
		d.virtual = true
	default:
		return nil, cfgErr(fmt.Sprintf("pathStyle %q is not one of auto, on, off.", c.PathStyle), `Set "pathStyle" to "auto", "on" or "off".`)
	}
	timeout := DefaultS3RequestTimeout
	if c.RequestTimeoutSeconds > 0 {
		timeout = time.Duration(c.RequestTimeoutSeconds) * time.Second
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.DialContext = (&net.Dialer{Timeout: DefaultS3DialTimeout, KeepAlive: 30 * time.Second}).DialContext
	tr.ResponseHeaderTimeout = timeout
	if c.TLSSkipVerify {
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // opt-in per destination for self-signed S3 servers
	}
	d.client = &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return d, nil
}

// normPrefix cleans a configured key prefix: "" or "a/b/".
func normPrefix(p string) (string, error) {
	p = strings.Trim(p, "/")
	if p == "" {
		return "", nil
	}
	if _, err := cleanKey(p); err != nil {
		return "", err
	}
	return p + "/", nil
}

// listPrefix cleans a List prefix: "" is everything; a trailing "/" is kept.
func listPrefix(p string) (string, error) {
	p = strings.TrimLeft(p, "/")
	t := strings.TrimSuffix(p, "/")
	if t == "" {
		return "", nil
	}
	if _, err := cleanKey(t); err != nil {
		return "", err
	}
	return p, nil
}

func (d *s3Dest) key(key string) (string, error) {
	k, err := cleanKey(key)
	if err != nil {
		return "", err
	}
	return d.prefix + k, nil
}

// ---- Destination ----

func (d *s3Dest) Put(ctx context.Context, key string, r io.Reader, size int64) error {
	k, err := d.key(key)
	if err != nil {
		return err
	}
	partSize := d.partSize
	if size > 0 && (size+partSize-1)/partSize > s3MaxParts {
		partSize = (size + s3MaxParts - 1) / s3MaxParts
	}
	if size >= 0 && size <= partSize {
		buf := make([]byte, size)
		if n, err := io.ReadFull(r, buf); err != nil {
			return shortSource(n, size, err)
		}
		return d.explain("upload", k, d.putObject(ctx, k, buf))
	}
	return d.explain("upload", k, d.putParts(ctx, k, r, size, partSize))
}

func (d *s3Dest) Get(ctx context.Context, key string, off, length int64) (io.ReadCloser, error) {
	k, err := d.key(key)
	if err != nil {
		return nil, err
	}
	if length == 0 {
		return io.NopCloser(bytes.NewReader(nil)), nil
	}
	h := http.Header{}
	if off > 0 || length > 0 {
		end := ""
		if length > 0 {
			end = strconv.FormatInt(off+length-1, 10)
		}
		h.Set("Range", fmt.Sprintf("bytes=%d-%s", off, end))
	}
	resp, err := d.do(ctx, s3Req{method: http.MethodGet, key: k, header: h, idempotent: true})
	if err != nil {
		var he *s3HTTPError
		if errors.As(err, &he) && he.Status == http.StatusRequestedRangeNotSatisfiable {
			return io.NopCloser(bytes.NewReader(nil)), nil // offset at or past the end
		}
		return nil, d.explain("download", k, err)
	}
	return resp.Body, nil
}

func (d *s3Dest) Stat(ctx context.Context, key string) (ObjectInfo, error) {
	k, err := d.key(key)
	if err != nil {
		return ObjectInfo{}, err
	}
	resp, err := d.do(ctx, s3Req{method: http.MethodHead, key: k, idempotent: true})
	if err != nil {
		return ObjectInfo{}, d.explain("stat", k, err)
	}
	_ = resp.Body.Close()
	mt, _ := http.ParseTime(resp.Header.Get("Last-Modified"))
	return ObjectInfo{Key: strings.TrimPrefix(k, d.prefix), Size: resp.ContentLength, ModTime: mt}, nil
}

func (d *s3Dest) List(ctx context.Context, prefix string) ([]ObjectInfo, error) {
	p, err := listPrefix(prefix)
	if err != nil {
		return nil, err
	}
	var out []ObjectInfo
	token := ""
	for {
		q := url.Values{"list-type": {"2"}, "prefix": {d.prefix + p}}
		if token != "" {
			q.Set("continuation-token", token)
		}
		resp, err := d.do(ctx, s3Req{method: http.MethodGet, query: q, idempotent: true})
		if err != nil {
			return nil, d.explain("list", d.prefix+p, err)
		}
		var res struct {
			IsTruncated           bool   `xml:"IsTruncated"`
			NextContinuationToken string `xml:"NextContinuationToken"`
			Contents              []struct {
				Key          string    `xml:"Key"`
				Size         int64     `xml:"Size"`
				LastModified time.Time `xml:"LastModified"`
			} `xml:"Contents"`
		}
		err = xml.NewDecoder(resp.Body).Decode(&res)
		_ = resp.Body.Close()
		if err != nil {
			return nil, problemf("s3_bad_response", "The S3 server sent a list response Kild cannot read", err.Error(),
				"Check that the endpoint is an S3-compatible API (not a web console URL).", err)
		}
		for _, c := range res.Contents {
			out = append(out, ObjectInfo{Key: strings.TrimPrefix(c.Key, d.prefix), Size: c.Size, ModTime: c.LastModified})
		}
		if !res.IsTruncated {
			break
		}
		if token = res.NextContinuationToken; token == "" {
			return nil, halfList("The S3 server")
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

func (d *s3Dest) Delete(ctx context.Context, key string) error {
	k, err := d.key(key)
	if err != nil {
		return err
	}
	resp, err := d.do(ctx, s3Req{method: http.MethodDelete, key: k, idempotent: true})
	var he *s3HTTPError
	if errors.As(err, &he) && he.Status == http.StatusNotFound {
		return nil
	}
	if err != nil {
		return d.explain("delete", k, err)
	}
	_ = resp.Body.Close()
	return nil
}

func (d *s3Dest) Free(context.Context) (int64, error) { return -1, nil }

// ---- uploads ----

// errSource marks failures of the backup stream itself (not of S3).
var errSource = errors.New("reading the backup stream")

func shortSource(n int, size int64, err error) error {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return fmt.Errorf("%w: it ended after %d of %d bytes", errSource, n, size)
	}
	return fmt.Errorf("%w: %w", errSource, err)
}

func (d *s3Dest) putObject(ctx context.Context, key string, data []byte) error {
	resp, err := d.do(ctx, s3Req{method: http.MethodPut, key: key, body: data, idempotent: true})
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	return nil
}

// putParts uploads r in parts of partSize; a body that turns out to fit in
// one part goes as a single PUT. Any failure aborts the multipart upload.
func (d *s3Dest) putParts(ctx context.Context, key string, r io.Reader, size, partSize int64) error {
	if size >= 0 {
		r = io.LimitReader(r, size)
	}
	buf := make([]byte, partSize)
	n, err := io.ReadFull(r, buf)
	total := int64(n)
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		if size >= 0 && total != size {
			return shortSource(n, size, err)
		}
		return d.putObject(ctx, key, buf[:n])
	}
	if err != nil {
		return shortSource(n, size, err)
	}
	id, err := d.createUpload(ctx, key)
	if err != nil {
		return err
	}
	done := false
	defer func() {
		if !done {
			d.abortUpload(ctx, key, id)
		}
	}()

	gctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		mu       sync.Mutex
		etags    []string
		firstErr error
		wg       sync.WaitGroup
	)
	fail := func(e error) {
		mu.Lock()
		if firstErr == nil {
			firstErr = e
			cancel()
		}
		mu.Unlock()
	}
	pool := make(chan []byte, d.maxParallel) // free part buffers; nil = not allocated yet
	for range d.maxParallel - 1 {
		pool <- nil
	}
	part, last := buf[:n], false
	for num := 1; ; num++ {
		if num > s3MaxParts {
			fail(problemf("s3_too_large", "The backup is too large for S3 multipart with the current part size",
				fmt.Sprintf("S3 allows at most %d parts and %d-byte parts ran out.", s3MaxParts, partSize),
				`Raise "partSizeBytes" in the destination (or the S3 part size setting), e.g. to 67108864 (64 MiB).`, nil))
			break
		}
		mu.Lock()
		etags = append(etags, "")
		mu.Unlock()
		wg.Add(1)
		go func(num int, data, backing []byte) {
			defer wg.Done()
			etag, err := d.uploadPart(gctx, key, id, num, data)
			if err != nil {
				fail(err)
			} else {
				mu.Lock()
				etags[num-1] = etag
				mu.Unlock()
			}
			pool <- backing
		}(num, part, buf)
		if last {
			break
		}
		var b []byte
		select {
		case b = <-pool:
		case <-gctx.Done():
		}
		if gctx.Err() != nil {
			break
		}
		if b == nil {
			b = make([]byte, partSize)
		}
		n, err := io.ReadFull(r, b)
		total += int64(n)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
			fail(fmt.Errorf("%w: %w", errSource, err))
			break
		}
		buf, part, last = b, b[:n], err != nil
	}
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if size >= 0 && total != size {
		return fmt.Errorf("%w: it ended after %d of %d bytes", errSource, total, size)
	}
	if err := d.completeUpload(ctx, key, id, etags); err != nil {
		return err
	}
	done = true
	return nil
}

func (d *s3Dest) createUpload(ctx context.Context, key string) (string, error) {
	resp, err := d.do(ctx, s3Req{method: http.MethodPost, key: key, query: url.Values{"uploads": {""}}})
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	var res struct {
		UploadID string `xml:"UploadId"`
	}
	if err := xml.NewDecoder(resp.Body).Decode(&res); err != nil || res.UploadID == "" {
		return "", problemf("s3_bad_response", "The S3 server did not return a multipart upload id",
			fmt.Sprintf("CreateMultipartUpload answered without an UploadId (%v).", err),
			`Check that the endpoint is an S3-compatible API; if it does not support multipart uploads, raise "partSizeBytes" above the backup size.`, err)
	}
	return res.UploadID, nil
}

func (d *s3Dest) uploadPart(ctx context.Context, key, id string, num int, data []byte) (string, error) {
	q := url.Values{"partNumber": {strconv.Itoa(num)}, "uploadId": {id}}
	resp, err := d.do(ctx, s3Req{method: http.MethodPut, key: key, query: q, body: data, idempotent: true})
	if err != nil {
		return "", err
	}
	_ = resp.Body.Close()
	return resp.Header.Get("ETag"), nil
}

func (d *s3Dest) completeUpload(ctx context.Context, key, id string, etags []string) error {
	var b bytes.Buffer
	b.WriteString("<CompleteMultipartUpload>")
	for i, e := range etags {
		fmt.Fprintf(&b, "<Part><PartNumber>%d</PartNumber><ETag>", i+1)
		_ = xml.EscapeText(&b, []byte(e))
		b.WriteString("</ETag></Part>")
	}
	b.WriteString("</CompleteMultipartUpload>")
	resp, err := d.do(ctx, s3Req{method: http.MethodPost, key: key, query: url.Values{"uploadId": {id}}, body: b.Bytes()})
	if err != nil {
		return err
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, s3ErrBodyLimit))
	_ = resp.Body.Close()
	if err != nil {
		return err
	}
	// S3 may answer 200 and still fail: the error is then in the body.
	if bytes.Contains(body, []byte("<Error>")) {
		return parseS3Error(resp, body)
	}
	return nil
}

// abortUpload runs even when ctx is cancelled, so no parts are left billed.
func (d *s3Dest) abortUpload(ctx context.Context, key, id string) {
	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), DefaultS3RequestTimeout)
	defer cancel()
	resp, err := d.do(actx, s3Req{method: http.MethodDelete, key: key, query: url.Values{"uploadId": {id}}, idempotent: true})
	if err == nil {
		_ = resp.Body.Close()
	}
}

// ---- requests ----

type s3Req struct {
	method     string
	key        string // full object key; "" for the bucket
	query      url.Values
	header     http.Header
	body       []byte
	idempotent bool // safe to resend after a network error or a 5xx
}

// objectURL builds the request URL for key (path or virtual-host style).
func (d *s3Dest) objectURL(key string, q url.Values) *url.URL {
	u := *d.endpoint
	p := strings.TrimSuffix(u.Path, "/")
	if d.virtual {
		u.Host = d.bucket + "." + u.Host
	} else {
		p += "/" + d.bucket
	}
	if key != "" {
		p += "/" + key
	}
	if p == "" {
		p = "/"
	}
	u.Path, u.RawPath = p, s3Encode(p, true)
	u.RawQuery = canonicalQuery(q)
	return &u
}

func (d *s3Dest) do(ctx context.Context, rq s3Req) (*http.Response, error) {
	u := d.objectURL(rq.key, rq.query)
	hash := s3EmptySHA256
	if len(rq.body) > 0 {
		sum := sha256.Sum256(rq.body)
		hash = hex.EncodeToString(sum[:])
	}
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, rq.method, u.String(), nil)
		if err != nil {
			return nil, err
		}
		req.URL = u
		for k, v := range rq.header {
			req.Header[k] = v
		}
		if rq.body != nil {
			req.Body = io.NopCloser(bytes.NewReader(rq.body))
			req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(rq.body)), nil }
			req.ContentLength = int64(len(rq.body))
			if req.ContentLength == 0 {
				req.Body = http.NoBody
			}
		}
		d.sign(req, hash, d.now())
		resp, err := d.client.Do(req)
		var herr error
		retry := false
		switch {
		case err != nil:
			retry = rq.idempotent && ctx.Err() == nil
		case resp.StatusCode < 300:
			return resp, nil
		default:
			body, _ := io.ReadAll(io.LimitReader(resp.Body, s3ErrBodyLimit))
			_ = resp.Body.Close()
			he := parseS3Error(resp, body)
			herr = he
			retry = he.Status == http.StatusServiceUnavailable || he.Code == "SlowDown" ||
				(rq.idempotent && (he.Status == 500 || he.Status == 502 || he.Status == 504))
		}
		if !retry || attempt >= d.retries {
			if err != nil {
				return nil, err
			}
			return nil, herr
		}
		delay := d.retryBase << attempt
		delay += time.Duration(rand.Int64N(int64(delay)/2 + 1))
		t := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		case <-t.C:
		}
	}
}

// ---- SigV4 ----

// sign adds SigV4 header auth to req: every header already set plus host.
func (d *s3Dest) sign(req *http.Request, payloadHash string, now time.Time) {
	amzDate := now.UTC().Format(s3TimeFormat)
	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	if d.token != "" {
		req.Header.Set("X-Amz-Security-Token", d.token)
	}
	signed := []string{"host"}
	for k := range req.Header {
		signed = append(signed, strings.ToLower(k))
	}
	sort.Strings(signed)
	canon := canonicalRequest(req.Method, req.URL.EscapedPath(), req.URL.Query(), req.Header, req.URL.Host, signed, payloadHash)
	scope := amzDate[:8] + "/" + d.region + "/s3/aws4_request"
	req.Header.Set("Authorization", fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s,SignedHeaders=%s,Signature=%s",
		d.accessKey, scope, strings.Join(signed, ";"), sigV4(d.secret, d.region, amzDate, canon)))
}

// canonicalRequest is SigV4's canonical request; signed must be sorted and
// lowercase. Shared by the client and the test server's verifier.
func canonicalRequest(method, escapedPath string, q url.Values, h http.Header, host string, signed []string, payloadHash string) string {
	var b strings.Builder
	b.WriteString(method + "\n" + escapedPath + "\n" + canonicalQuery(q) + "\n")
	for _, name := range signed {
		v := host
		if name != "host" {
			v = strings.Join(h.Values(name), ",")
		}
		b.WriteString(name + ":" + strings.Join(strings.Fields(v), " ") + "\n")
	}
	b.WriteString("\n" + strings.Join(signed, ";") + "\n" + payloadHash)
	return b.String()
}

// sigV4 returns the hex signature of a canonical request.
func sigV4(secret, region, amzDate, canon string) string {
	sum := sha256.Sum256([]byte(canon))
	scope := amzDate[:8] + "/" + region + "/s3/aws4_request"
	sts := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + hex.EncodeToString(sum[:])
	k := hmacSHA256([]byte("AWS4"+secret), amzDate[:8])
	k = hmacSHA256(k, region)
	k = hmacSHA256(k, "s3")
	k = hmacSHA256(k, "aws4_request")
	return hex.EncodeToString(hmacSHA256(k, sts))
}

func hmacSHA256(key []byte, data string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(data))
	return m.Sum(nil)
}

func canonicalQuery(q url.Values) string {
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		vs := append([]string(nil), q[k]...)
		sort.Strings(vs)
		for _, v := range vs {
			parts = append(parts, s3Encode(k, false)+"="+s3Encode(v, false))
		}
	}
	return strings.Join(parts, "&")
}

// s3Encode percent-encodes everything but RFC 3986 unreserved characters
// (and "/" when keepSlash), as SigV4 requires.
func s3Encode(s string, keepSlash bool) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.' || c == '~' || (keepSlash && c == '/') {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// ---- errors ----

// s3HTTPError is a non-2xx S3 answer with its XML error body.
type s3HTTPError struct {
	Status       int    `xml:"-"`
	Code         string `xml:"Code"`
	Message      string `xml:"Message"`
	Region       string `xml:"Region"`
	Endpoint     string `xml:"Endpoint"`
	ServerTime   string `xml:"ServerTime"`
	RequestID    string `xml:"RequestId"`
	BucketRegion string `xml:"-"`
	Date         string `xml:"-"`
}

func (e *s3HTTPError) Error() string {
	return strings.TrimSpace(fmt.Sprintf("S3 answered HTTP %d %s %s", e.Status, e.Code, e.Message))
}

func parseS3Error(resp *http.Response, body []byte) *s3HTTPError {
	e := &s3HTTPError{}
	_ = xml.Unmarshal(body, e)
	e.Status = resp.StatusCode
	e.BucketRegion = resp.Header.Get("X-Amz-Bucket-Region")
	e.Date = resp.Header.Get("Date")
	if e.Region == "" {
		e.Region = e.BucketRegion
	}
	return e
}

var s3Perm = map[string]string{
	"upload": "s3:PutObject", "download": "s3:GetObject", "stat": "s3:GetObject",
	"list": "s3:ListBucket", "delete": "s3:DeleteObject", "abort": "s3:AbortMultipartUpload",
}

// explain turns a request error into ErrObjectNotFound or a *Problem.
func (d *s3Dest) explain(op, key string, err error) error {
	if err == nil {
		return nil
	}
	var p *Problem
	if errors.As(err, &p) || errors.Is(err, context.Canceled) {
		return err
	}
	var he *s3HTTPError
	if errors.As(err, &he) {
		return d.httpProblem(op, key, he)
	}
	if errors.Is(err, errSource) {
		return err // the source failed, not S3
	}
	return d.netProblem(err)
}

func (d *s3Dest) endpointFlag() string {
	if strings.HasSuffix(d.endpoint.Hostname(), "amazonaws.com") {
		return ""
	}
	return " --endpoint-url " + d.endpoint.String()
}

func (d *s3Dest) httpProblem(op, key string, e *s3HTTPError) error {
	what := fmt.Sprintf("Could not %s s3://%s/%s", op, d.bucket, key)
	if key == "" || op == "list" {
		what = fmt.Sprintf("Could not list s3://%s/%s", d.bucket, key)
	}
	perm := s3Perm[op]
	switch {
	case e.Code == "NoSuchKey" || (e.Status == http.StatusNotFound && e.Code == "" && op != "list"):
		return fmt.Errorf("%w: %s", ErrObjectNotFound, key)
	case e.Code == "NoSuchBucket":
		return problemf("s3_no_bucket", what, fmt.Sprintf("The bucket %q does not exist at %s.", d.bucket, d.endpoint),
			fmt.Sprintf("Create it: aws s3 mb s3://%s --region %s%s (MinIO: mc mb <alias>/%s), or fix \"bucket\" in the destination.",
				d.bucket, d.region, d.endpointFlag(), d.bucket), e)
	case e.Code == "AccessDenied" || e.Code == "AllAccessDisabled":
		return problemf("s3_access_denied", what,
			fmt.Sprintf("The access key %s is not allowed %s on bucket %q (%s).", d.accessKey, perm, d.bucket, e.Message),
			fmt.Sprintf("Grant %s on arn:aws:s3:::%s/* (s3:ListBucket on arn:aws:s3:::%s) in the key's IAM policy, or on MinIO attach a policy with it: mc admin policy attach <alias> readwrite --user %s.",
				perm, d.bucket, d.bucket, d.accessKey), e)
	case e.Code == "SignatureDoesNotMatch" || e.Code == "InvalidAccessKeyId" || e.Code == "InvalidToken" || e.Code == "ExpiredToken" || e.Code == "TokenRefreshRequired":
		return problemf("s3_bad_credentials", what,
			fmt.Sprintf("The S3 server rejected the credentials (%s: %s).", e.Code, e.Message),
			`Check that "accessKeyId" and "secretAccessKey" are a matching pair for this endpoint (no stray spaces), and that "sessionToken" is set and current if the key is temporary.`, e)
	case e.Status == http.StatusForbidden && e.Code == "":
		return problemf("s3_access_denied", what,
			fmt.Sprintf("The S3 server answered 403 Forbidden without details (key %s, needs %s).", d.accessKey, perm),
			fmt.Sprintf("Check the key pair, then grant %s on arn:aws:s3:::%s/* to it.", perm, d.bucket), e)
	case e.Code == "RequestTimeTooSkewed":
		server := e.ServerTime
		if server == "" {
			server = e.Date
		}
		return problemf("s3_clock_skew", what,
			fmt.Sprintf("This server's clock is too far from the S3 server's (S3: %s, here: %s); signed requests are only valid for 15 minutes.",
				server, d.now().UTC().Format(time.RFC3339)),
			"Sync the clock: sudo timedatectl set-ntp true (then check with timedatectl status).", e)
	case e.Status == http.StatusMovedPermanently || e.Code == "PermanentRedirect" || e.Code == "AuthorizationHeaderMalformed" || e.Code == "IllegalLocationConstraintException":
		why := fmt.Sprintf("The bucket %q is not in region %q", d.bucket, d.region)
		fix := `Set "region" in the destination to the bucket's region.`
		if e.Region != "" && e.Region != d.region {
			why += fmt.Sprintf("; the server says it is in %q", e.Region)
			fix = fmt.Sprintf(`Set "region" to %q in the destination.`, e.Region)
		}
		if e.Endpoint != "" {
			fix += " The server points to endpoint " + e.Endpoint + "."
		}
		return problemf("s3_region", what, why+".", fix, e)
	case e.Code == "EntityTooLarge":
		return problemf("s3_too_large", what, "The S3 server refused the object or part as too large ("+e.Message+").",
			`Lower "partSizeBytes" in the destination (S3 allows parts up to 5 GiB), or raise the server's object size limit.`, e)
	case e.Code == "EntityTooSmall":
		return problemf("s3_part_too_small", what, "The S3 server refused a part as too small ("+e.Message+").",
			`Set "partSizeBytes" to at least 5242880 (5 MiB) or to what the server requires.`, e)
	case e.Code == "NoSuchUpload":
		return problemf("s3_upload_gone", what, "The multipart upload was removed on the server while Kild was uploading (a lifecycle rule or another client aborted it).",
			"Run the backup again; if it keeps happening, check the bucket's lifecycle rules for AbortIncompleteMultipartUpload with a very short delay.", e)
	case e.Code == "SlowDown" || e.Status == http.StatusServiceUnavailable:
		return problemf("s3_slow_down", what, fmt.Sprintf("The S3 server is throttling or unavailable (HTTP %d %s) and still was after %d retries.", e.Status, e.Code, d.retries),
			`Run the backup again later, lower "maxParallel" in the destination, or spread backup schedules apart.`, e)
	}
	return problemf("s3_error", what, e.Error()+".",
		"Check the S3 server's logs for request id "+orDash(e.RequestID)+" and the destination's settings, then run the backup again.", e)
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func (d *s3Dest) netProblem(err error) error {
	host := d.endpoint.Host
	what := "Could not reach the S3 endpoint " + d.endpoint.String()
	var dnsErr *net.DNSError
	var unknownCA x509.UnknownAuthorityError
	var hostErr x509.HostnameError
	var invalid x509.CertificateInvalidError
	var rec tls.RecordHeaderError
	var ne net.Error
	switch {
	case errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()):
		return problemf("s3_timeout", what, "The request timed out: "+err.Error()+".",
			fmt.Sprintf(`Check the network path to %s (curl -v %s), or raise "requestTimeoutSeconds" in the destination.`, host, d.endpoint), err)
	case errors.As(err, &dnsErr):
		return problemf("s3_dns", what, fmt.Sprintf("The host name %q does not resolve (%v).", dnsErr.Name, dnsErr.Err),
			fmt.Sprintf(`Check "endpoint" for typos and that this server's DNS works: nslookup %s.`, dnsErr.Name), err)
	case errors.Is(err, syscall.ECONNREFUSED) || strings.Contains(err.Error(), "refused"):
		return problemf("s3_connect", what, fmt.Sprintf("Nothing accepted the connection at %s.", host),
			fmt.Sprintf("Check that the S3 server is running and listening on %s and no firewall blocks it: curl -v %s.", host, d.endpoint), err)
	case errors.As(err, &unknownCA):
		return problemf("s3_tls_unknown_ca", what, "The endpoint's TLS certificate is signed by a CA this server does not trust (self-signed or private CA).",
			`Trust the CA: sudo cp ca.crt /usr/local/share/ca-certificates/ && sudo update-ca-certificates; or set "tlsSkipVerify": true in the destination (traffic is then not authenticated).`, err)
	case errors.As(err, &hostErr):
		return problemf("s3_tls_hostname", what, "The endpoint's TLS certificate is not valid for "+hostErr.Host+".",
			`Use the host name the certificate was issued for in "endpoint"; for bucket names with dots set "pathStyle": "on".`, err)
	case errors.As(err, &invalid):
		return problemf("s3_tls", what, "The endpoint's TLS certificate is invalid: "+invalid.Error()+".",
			`Renew the S3 server's certificate, check this server's clock (timedatectl status), or set "tlsSkipVerify": true (insecure).`, err)
	case errors.As(err, &rec):
		return problemf("s3_tls_plain", what, "The endpoint answered plain HTTP to a TLS (https) request.",
			`Use http:// in "endpoint" (or enable TLS on the S3 server).`, err)
	}
	return problemf("s3_network", what, err.Error()+".",
		fmt.Sprintf("Check that %s is reachable from this server: curl -v %s.", host, d.endpoint), err)
}
