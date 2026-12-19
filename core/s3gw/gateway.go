// Package s3gw is the S3 protocol layer: an http.Handler that speaks the S3
// REST API (SigV4 auth, XML, errors, CORS) and stores data through a storage
// component (kild.storage.v1). It knows nothing about Kild documents or the
// database: buckets and keys come from a Resolver. See docs/24-p2-storage.md.
package s3gw

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/gen/kild/storage/v1/storagev1connect"
)

// Permission is what a key may do in its bucket.
type Permission int

const (
	PermRead Permission = iota
	PermReadWrite
)

// Key is an access key. A key belongs to exactly one bucket.
type Key struct {
	AccessKeyID, Secret, Bucket string
	Permission                  Permission
	ExpiresAt                   time.Time // zero: never
}

// Bucket is a bucket as the gateway sees it.
type Bucket struct {
	Name       string // S3 name clients use
	Backend    string // backend bucket name passed to the component
	Storage    storagev1connect.StorageServiceClient
	MaxBytes   int64 // 0: no quota
	PublicRead bool  // anonymous GET/HEAD of objects allowed
	// PublicList allows anonymous listing too (with PublicRead).
	PublicList bool
	// PublicPrefixes limit public reads and listings to keys under them; empty: the whole bucket.
	PublicPrefixes []string
	// CORS are the bucket's own rules, first match wins; empty: setting s3.gateway.cors.origins.
	CORS      []CORSRule
	CreatedAt time.Time
}

var (
	ErrNoKey    = errors.New("s3gw: no such key")
	ErrNoBucket = errors.New("s3gw: no such bucket")
)

// Resolver supplies keys, buckets and usage, and receives accounting.
type Resolver interface {
	Key(ctx context.Context, accessKeyID string) (*Key, error)                       // ErrNoKey when unknown/revoked/expired
	Bucket(ctx context.Context, name string) (*Bucket, error)                        // ErrNoBucket
	Usage(ctx context.Context, b *Bucket) (bytes int64, err error)                   // cached by the resolver; used for quota
	Used(ctx context.Context, k *Key, b *Bucket, op string, bytesIn, bytesOut int64) // best-effort accounting hook, must not block
}

// Options configure a Gateway.
type Options struct {
	Resolver Resolver
	Config   *config.Resolver
	Logger   *slog.Logger
	Host     string // optional virtual-host base, overrides setting s3.gateway.host
}

// Gateway is the S3 http.Handler.
type Gateway struct {
	res  Resolver
	cfg  *config.Resolver
	log  *slog.Logger
	host string
	now  func() time.Time
}

// chain is where the gateway's settings resolve: instance-wide.
var chain = config.Instance

// New makes a Gateway.
func New(o Options) *Gateway {
	g := &Gateway{res: o.Resolver, cfg: o.Config, log: o.Logger, host: o.Host, now: time.Now}
	if g.cfg == nil {
		g.cfg = config.NewResolver(nil, nil)
	}
	if g.log == nil {
		g.log = slog.Default()
	}
	return g
}

// Region is the region clients sign for and buckets report.
func (g *Gateway) Region() string { return SetRegion.Get(g.cfg, chain) }

// Serve runs an http.Server for the gateway on ln until ctx ends.
func (g *Gateway) Serve(ctx context.Context, ln net.Listener) error {
	srv := &http.Server{
		Handler:           g,
		ReadHeaderTimeout: SetReadHeaderTimeout.Get(g.cfg, chain),
		ReadTimeout:       SetReadTimeout.Get(g.cfg, chain),
		WriteTimeout:      SetWriteTimeout.Get(g.cfg, chain),
		IdleTimeout:       SetIdleTimeout.Get(g.cfg, chain),
		MaxHeaderBytes:    SetMaxHeaderBytes.Get(g.cfg, chain),
		ErrorLog:          slog.NewLogLogger(g.log.Handler(), slog.LevelDebug),
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), SetShutdownGrace.Get(g.cfg, chain))
			defer cancel()
			if err := srv.Shutdown(sctx); err != nil {
				_ = srv.Close()
			}
		case <-done:
		}
	}()
	err := srv.Serve(ln)
	if errors.Is(err, http.ErrServerClosed) {
		<-ctx.Done()
		return nil
	}
	return err
}

// authInfo is who sent a request and how its payload is framed.
type authInfo struct {
	key        *Key // nil: anonymous
	presigned  bool
	payload    string // x-amz-content-sha256 value (or UNSIGNED-PAYLOAD)
	signingKey []byte
	seedSig    string
	amzDate    string
	scope      string
}

// req is one request in flight.
type req struct {
	g      *Gateway
	w      *statusWriter
	r      *http.Request
	ctx    context.Context
	id     string
	op     string
	bucket string // S3 name from the request
	key    string // object key
	auth   *authInfo
	b      *Bucket
	in     int64
	out    int64

	looked bool // lookupBucket ran: lb and lerr hold its answer
	lb     *Bucket
	lerr   error
}

// lookupBucket resolves the request's bucket once, for CORS and authorization.
func (q *req) lookupBucket() (*Bucket, error) {
	if !q.looked {
		q.looked = true
		q.lb, q.lerr = q.g.res.Bucket(q.ctx, q.bucket)
	}
	return q.lb, q.lerr
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (s *statusWriter) WriteHeader(code int) {
	if s.status == 0 {
		s.status = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusWriter) Write(p []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	return s.ResponseWriter.Write(p)
}

func (s *statusWriter) Unwrap() http.ResponseWriter { return s.ResponseWriter }

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return strings.ToUpper(hex.EncodeToString(b))
}

func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	q := &req{g: g, w: &statusWriter{ResponseWriter: w}, r: r, ctx: r.Context(), id: randHex(8)}
	hid := make([]byte, 32)
	_, _ = rand.Read(hid)
	h := w.Header()
	h.Set("x-amz-request-id", q.id)
	h.Set("x-amz-id-2", base64.StdEncoding.EncodeToString(hid))
	h.Set("Server", "Kild")
	start := g.now()
	defer func() {
		if q.b != nil && g.res != nil {
			var k *Key
			if q.auth != nil {
				k = q.auth.key
			}
			g.res.Used(context.WithoutCancel(q.ctx), k, q.b, q.op, q.in, q.out)
		}
		lvl := slog.LevelDebug
		if q.w.status >= 500 {
			lvl = slog.LevelWarn
		}
		g.log.Log(q.ctx, lvl, "s3 request", "id", q.id, "op", q.op, "method", r.Method, "bucket", q.bucket, "key", q.key,
			"status", q.w.status, "in", q.in, "out", q.out, "took", g.now().Sub(start))
	}()
	q.bucket, q.key = g.address(r)
	if g.cors(q) {
		return
	}
	op, write, unsupported := classify(r.Method, q.bucket, q.key, r.URL.Query(), r.Header)
	q.op = op
	if err := q.authenticate(); err != nil {
		q.fail(err)
		return
	}
	if unsupported != nil {
		q.fail(unsupported)
		return
	}
	if err := q.authorize(write); err != nil {
		q.fail(err)
		return
	}
	if err := q.dispatch(); err != nil {
		q.fail(err)
	}
}

// address splits a request into bucket and key, path-style or virtual-host style.
func (g *Gateway) address(r *http.Request) (bucket, key string) {
	base := g.host
	if base == "" {
		base = SetHost.Get(g.cfg, chain)
	}
	if base != "" {
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		if b, ok := strings.CutSuffix(strings.ToLower(host), "."+strings.ToLower(base)); ok && b != "" {
			return b, strings.TrimPrefix(r.URL.Path, "/")
		}
	}
	bucket, key, _ = strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	return bucket, key
}

// ---- CORS ----

var corsExpose = "ETag, Content-Length, Content-Range, Accept-Ranges, Last-Modified, x-amz-request-id, x-amz-id-2, x-amz-version-id, x-amz-delete-marker, x-amz-meta-*, " +
	"x-amz-checksum-crc32, x-amz-checksum-crc32c, x-amz-checksum-crc64nvme, x-amz-checksum-sha1, x-amz-checksum-sha256, x-amz-mp-parts-count"

func (g *Gateway) originAllowed(origin string) bool {
	for _, o := range strings.Split(SetCORSOrigins.Get(g.cfg, chain), ",") {
		if o = strings.TrimSpace(o); o == "*" || o != "" && strings.EqualFold(o, origin) {
			return true
		}
	}
	return false
}

// cors sets CORS headers and answers preflights; true when it answered.
func (g *Gateway) cors(q *req) bool {
	r, h := q.r, q.w.Header()
	origin := r.Header.Get("Origin")
	preflight := r.Method == http.MethodOptions
	if origin == "" {
		if preflight {
			q.op = "OPTIONS"
			q.fail(errf(http.StatusBadRequest, "BadRequest", "Insufficient information. Origin request header needed. Fix: OPTIONS is for browser CORS preflights; send Origin and Access-Control-Request-Method."))
		}
		return preflight
	}
	h.Add("Vary", "Origin")
	if q.bucket != "" && g.res != nil {
		if b, err := q.lookupBucket(); err == nil && b != nil && len(b.CORS) > 0 {
			return g.bucketCORS(q, b, origin, preflight)
		}
	}
	if !g.originAllowed(origin) {
		if preflight {
			q.op = "OPTIONS"
			q.fail(errf(http.StatusForbidden, "AccessForbidden", "CORSResponse: This CORS request is not allowed. Why: origin %s is not in setting s3.gateway.cors.origins. Fix: add it there (comma-separated) or set it to *, or give the bucket CORS rules of its own in its Access tab.", origin))
		}
		return preflight
	}
	h.Set("Access-Control-Allow-Origin", origin)
	h.Set("Access-Control-Allow-Credentials", "true")
	h.Set("Access-Control-Expose-Headers", corsExpose)
	if !preflight {
		return false
	}
	q.op = "OPTIONS"
	method := r.Header.Get("Access-Control-Request-Method")
	if method == "" {
		q.fail(errf(http.StatusBadRequest, "BadRequest", "Insufficient information. Access-Control-Request-Method header needed."))
		return true
	}
	h.Add("Vary", "Access-Control-Request-Method")
	h.Add("Vary", "Access-Control-Request-Headers")
	h.Set("Access-Control-Allow-Methods", "GET, PUT, POST, DELETE, HEAD")
	if rh := r.Header.Get("Access-Control-Request-Headers"); rh != "" {
		h.Set("Access-Control-Allow-Headers", rh)
	}
	h.Set("Access-Control-Max-Age", strconv.Itoa(int(SetCORSMaxAge.Get(g.cfg, chain)/time.Second)))
	q.w.WriteHeader(http.StatusOK)
	return true
}

// ---- operation classification ----

// subresources S3 defines that the gateway does not implement, with the
// operation-name suffix used in the 501 message.
var unsupportedSub = map[string]string{
	"acl": "Acl", "policy": "Policy", "cors": "Cors", "lifecycle": "LifecycleConfiguration", "tagging": "Tagging",
	"website": "Website", "logging": "Logging", "notification": "NotificationConfiguration", "replication": "Replication",
	"encryption": "Encryption", "object-lock": "ObjectLockConfiguration", "accelerate": "AccelerateConfiguration",
	"requestPayment": "RequestPayment", "analytics": "AnalyticsConfiguration", "metrics": "MetricsConfiguration",
	"inventory": "InventoryConfiguration", "intelligent-tiering": "IntelligentTieringConfiguration",
	"ownershipControls": "OwnershipControls", "publicAccessBlock": "PublicAccessBlock", "policyStatus": "PolicyStatus",
	"retention": "Retention", "legal-hold": "LegalHold", "torrent": "Torrent", "restore": "Restore", "select": "Content",
	"attributes": "Attributes", "versions": "Versions", "session": "Session", "metadataTable": "MetadataTableConfiguration",
	"renameObject": "Rename",
}

var verbs = map[string]string{http.MethodGet: "Get", http.MethodHead: "Head", http.MethodPut: "Put", http.MethodPost: "Post", http.MethodDelete: "Delete"}

const whyAccess = "Why: Kild manages access with per-bucket keys and the bucket's public flag, not S3 ACLs, policies or bucket configuration."

const (
	whyCORS   = "Why: a Kild bucket's CORS rules are part of its config, staged and reviewed like every change (GetBucketCors reads them). Fix: edit them in the bucket's Access tab, or PUT /v1/environments/{env}/buckets/{id}/access with {\"cors\": [...]}."
	whyPublic = "Why: public access is the bucket's Public read setting, staged and reviewed like every change (GetBucketPolicy shows it as a policy). Fix: set it in the bucket's Access tab, or PUT /v1/environments/{env}/buckets/{id}/access with {\"publicRead\": true}."
)

// classify names the operation, says whether it writes, and returns a 501
// error for operations the gateway does not implement.
func classify(method, bucket, key string, q url.Values, h http.Header) (op string, write bool, unsupported *apiError) {
	scope := "Object"
	if key == "" {
		scope = "Bucket"
	}
	if bucket == "" {
		if method == http.MethodGet {
			return "ListBuckets", false, nil
		}
		return method + " /", true, errNotImplemented(method+" on the service root", "Why: buckets are created and deleted in Kild, not through S3.")
	}
	if key == "" && method == http.MethodGet { // read-only views of the bucket's access settings (D164)
		switch {
		case q.Has("cors"):
			return "GetBucketCors", false, nil
		case q.Has("policyStatus"):
			return "GetBucketPolicyStatus", false, nil
		case q.Has("policy"):
			return "GetBucketPolicy", false, nil
		}
	}
	for sub, name := range unsupportedSub {
		if !q.Has(sub) {
			continue
		}
		why := whyAccess
		switch sub {
		case "cors":
			why = whyCORS
		case "policy", "publicAccessBlock", "acl":
			why = whyPublic
		}
		op = verbs[method] + scope + name
		switch sub {
		case "versions":
			op = "ListObjectVersions"
		case "restore":
			op = "RestoreObject"
		case "select":
			op = "SelectObjectContent"
		case "session":
			op = "CreateSession"
		}
		return op, method != http.MethodGet && method != http.MethodHead, errNotImplemented(op, why)
	}
	has := q.Has
	if key == "" {
		switch method {
		case http.MethodGet:
			switch {
			case has("location"):
				return "GetBucketLocation", false, nil
			case has("versioning"):
				return "GetBucketVersioning", false, nil
			case has("uploads"):
				return "ListMultipartUploads", false, nil
			case q.Get("list-type") == "2":
				return "ListObjectsV2", false, nil
			}
			return "ListObjects", false, nil
		case http.MethodHead:
			return "HeadBucket", false, nil
		case http.MethodPut:
			if has("versioning") {
				return "PutBucketVersioning", true, errNotImplemented("PutBucketVersioning", "Why: Kild buckets are unversioned; deleted objects are gone.")
			}
			return "CreateBucket", true, nil
		case http.MethodDelete:
			return "DeleteBucket", true, errNotImplemented("DeleteBucket", "Why: buckets are deleted in Kild (remove the bucket from the canvas and deploy), so the data keeps its grace period (setting s3.buckets.delete_grace).")
		case http.MethodPost:
			if has("delete") {
				return "DeleteObjects", true, nil
			}
			return "PostObject", true, errNotImplemented("PostObject (browser form upload)", "Why: Kild's gateway accepts presigned PUT URLs for browser uploads instead of POST policies.")
		}
		return method + "Bucket", true, errNotImplemented(method+" on a bucket", "")
	}
	switch method {
	case http.MethodGet:
		if has("uploadId") {
			return "ListParts", false, nil
		}
		return "GetObject", false, nil
	case http.MethodHead:
		return "HeadObject", false, nil
	case http.MethodPut:
		copySrc := h.Get("x-amz-copy-source") != ""
		if has("partNumber") || has("uploadId") {
			if copySrc {
				return "UploadPartCopy", true, nil
			}
			return "UploadPart", true, nil
		}
		if copySrc {
			return "CopyObject", true, nil
		}
		return "PutObject", true, nil
	case http.MethodPost:
		if has("uploads") {
			return "CreateMultipartUpload", true, nil
		}
		if has("uploadId") {
			return "CompleteMultipartUpload", true, nil
		}
		return "PostObject", true, errNotImplemented("POST on an object", "")
	case http.MethodDelete:
		if has("uploadId") {
			return "AbortMultipartUpload", true, nil
		}
		return "DeleteObject", true, nil
	}
	return method + "Object", true, errNotImplemented(method+" on an object", "")
}

// ---- authentication ----

func (q *req) authenticate() error {
	r := q.r
	az := r.Header.Get("Authorization")
	qs := r.URL.Query()
	switch {
	case strings.HasPrefix(az, sigAlgorithm):
		return q.authHeader(az)
	case az != "" && (strings.HasPrefix(az, "AWS ") || strings.HasPrefix(az, "AWS4-ECDSA") || strings.HasPrefix(az, "AWS4-")):
		return q.refuseScheme(az)
	case az != "":
		return errf(http.StatusBadRequest, "InvalidArgument", "Unsupported Authorization Type. Why: the Authorization header is not AWS Signature Version 4. Fix: sign requests with SigV4 (AWS4-HMAC-SHA256), as every AWS SDK, minio-go, rclone and the aws CLI do.")
	case qs.Has("X-Amz-Algorithm") || qs.Has("X-Amz-Credential") || qs.Has("X-Amz-Signature"):
		return q.authQuery(qs)
	case qs.Has("AWSAccessKeyId") || qs.Has("Signature"):
		return q.refuseScheme("AWS ")
	}
	q.auth = &authInfo{payload: unsignedPayload}
	return nil
}

func (q *req) refuseScheme(az string) error {
	if strings.HasPrefix(az, "AWS4-ECDSA") {
		return errf(http.StatusBadRequest, "InvalidRequest", "The authorization mechanism you have provided is not supported (SigV4a, AWS4-ECDSA-P256-SHA256). Why: SigV4a is for multi-region access points, which Kild has no use for. Fix: sign with AWS4-HMAC-SHA256 (set the SDK's signature version to v4 and a single region).")
	}
	return errf(http.StatusBadRequest, "InvalidRequest", "The authorization mechanism you have provided is not supported. Please use AWS4-HMAC-SHA256. Why: AWS Signature Version 2 is deprecated and insecure; Kild only accepts SigV4. Fix: switch the client to SigV4 (aws CLI: `aws configure set default.s3.signature_version s3v4`; s3cmd: signature_v2 = False; boto3: Config(signature_version='s3v4')).")
}

func authMalformed(format string, a ...any) *apiError {
	return errf(http.StatusBadRequest, "AuthorizationHeaderMalformed", "The authorization header is malformed: "+format+". Fix: use an AWS SDK, minio-go, rclone or the aws CLI to sign requests.", a...)
}

func (q *req) checkRegion(region string) error {
	mine := q.g.Region()
	if region == mine || region == "us-east-1" || SetAcceptAnyRegion.Get(q.g.cfg, chain) {
		return nil
	}
	return errf(http.StatusBadRequest, "AuthorizationHeaderMalformed", "The authorization header is malformed; the region '%s' is wrong; expecting '%s'. Fix: set the client's region to %s (AWS_REGION), or turn on setting s3.gateway.accept_any_region.", region, mine, mine)
}

// lookupKey resolves an access key id.
func (q *req) lookupKey(id string) (*Key, error) {
	if q.g.res == nil {
		return nil, errf(http.StatusServiceUnavailable, "ServiceUnavailable", "The S3 gateway has no key resolver yet. Fix: wait for the server to finish starting.")
	}
	k, err := q.g.res.Key(q.ctx, id)
	if errors.Is(err, ErrNoKey) || err == nil && (k == nil || !k.ExpiresAt.IsZero() && !q.g.now().Before(k.ExpiresAt)) {
		return nil, errf(http.StatusForbidden, "InvalidAccessKeyId", "The AWS Access Key Id you provided does not exist in our records. Why: the key %s is unknown, revoked or expired. Fix: create a key in the bucket's Keys tab in Kild (or `kild buckets keys create`) and update AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY.", id)
	}
	if err != nil {
		q.g.log.Warn("s3 key lookup failed", "id", q.id, "err", err)
		return nil, errf(http.StatusServiceUnavailable, "ServiceUnavailable", "Kild could not look up the access key right now: %v. Fix: retry; if it persists, check the server log.", err)
	}
	return k, nil
}

func (q *req) authHeader(az string) error {
	r := q.r
	ah, err := parseAuthHeader(az)
	if err != nil {
		return authMalformed("%v", err)
	}
	if err := validSignedHeaders(ah.signed); err != nil {
		return authMalformed("%v", err)
	}
	if err := q.checkRegion(ah.cred.region); err != nil {
		return err
	}
	var t time.Time
	if v := r.Header.Get("x-amz-date"); v != "" {
		t, err = time.Parse(amzDateFormat, v)
	} else if v := r.Header.Get("Date"); v != "" {
		t, err = http.ParseTime(v)
	} else {
		return errAccessDenied("AWS authentication requires a valid Date or x-amz-date header. Fix: send x-amz-date (yyyymmddThhmmssZ) and sign it.")
	}
	if err != nil {
		return errAccessDenied("AWS authentication requires a valid Date or x-amz-date header: %v. Fix: send x-amz-date as yyyymmddThhmmssZ.", err)
	}
	t = t.UTC()
	amzDate := t.Format(amzDateFormat)
	if ah.cred.date != amzDate[:8] {
		return authMalformed("the Credential date %s is not the request date %s", ah.cred.date, amzDate[:8])
	}
	if err := q.checkSkew(t); err != nil {
		return err
	}
	payload := r.Header.Get("x-amz-content-sha256")
	switch {
	case payload == "":
		return errf(http.StatusBadRequest, "InvalidRequest", "Missing required header for this request: x-amz-content-sha256. Fix: send the hex SHA-256 of the body, or UNSIGNED-PAYLOAD, and sign it (SDKs do this).")
	case payload == unsignedPayload || payload == streamingSigned || payload == streamingSignedTrailer || payload == streamingUnsignedTrailer:
	case strings.HasPrefix(payload, "STREAMING-AWS4-ECDSA"):
		return q.refuseScheme("AWS4-ECDSA")
	case len(payload) == 64 && isHex(payload):
	default:
		return errInvalidArgument("x-amz-content-sha256 must be UNSIGNED-PAYLOAD, STREAMING-AWS4-HMAC-SHA256-PAYLOAD, STREAMING-AWS4-HMAC-SHA256-PAYLOAD-TRAILER, STREAMING-UNSIGNED-PAYLOAD-TRAILER, or a valid sha256 value; got %q.", payload)
	}
	k, err := q.lookupKey(ah.cred.accessKey)
	if err != nil {
		return err
	}
	key := signingKey(k.Secret, ah.cred.date, ah.cred.region, "s3")
	creq := canonicalRequest(r.Method, r.URL.Path, canonicalQuery(r.URL.Query(), ""), ah.signed, requestHeader(r), payload)
	sig := signature(key, stringToSign(amzDate, ah.cred.scope(), creq))
	if subtle.ConstantTimeCompare([]byte(sig), []byte(ah.signature)) != 1 {
		q.g.log.Debug("s3 signature mismatch", "id", q.id, "canonical", creq)
		return errSignatureMismatch
	}
	q.auth = &authInfo{key: k, payload: payload, signingKey: key, seedSig: sig, amzDate: amzDate, scope: ah.cred.scope()}
	return nil
}

func isHex(s string) bool {
	_, err := hex.DecodeString(s)
	return err == nil
}

func (q *req) checkSkew(t time.Time) error {
	skew := SetMaxSkew.Get(q.g.cfg, chain)
	now := q.g.now()
	if d := now.Sub(t); d > skew || d < -skew {
		return errf(http.StatusForbidden, "RequestTimeTooSkewed", "The difference between the request time (%s) and the server's time (%s) is too large (over %s). Why: the client's or the server's clock is wrong. Fix: sync the clock (e.g. `sudo timedatectl set-ntp true`), or raise setting s3.gateway.max_skew.",
			t.UTC().Format(time.RFC3339), now.UTC().Format(time.RFC3339), skew)
	}
	return nil
}

func queryParamsError(format string, a ...any) *apiError {
	return errf(http.StatusBadRequest, "AuthorizationQueryParametersError", format, a...)
}

func (q *req) authQuery(qs url.Values) error {
	r := q.r
	if alg := qs.Get("X-Amz-Algorithm"); alg != sigAlgorithm {
		if strings.HasPrefix(alg, "AWS4-ECDSA") {
			return q.refuseScheme(alg)
		}
		return queryParamsError("X-Amz-Algorithm only supports \"AWS4-HMAC-SHA256\"; got %q. Fix: presign with SigV4.", alg)
	}
	for _, p := range []string{"X-Amz-Credential", "X-Amz-Date", "X-Amz-Expires", "X-Amz-SignedHeaders", "X-Amz-Signature"} {
		if qs.Get(p) == "" {
			return queryParamsError("Query-string authentication version 4 requires the X-Amz-Algorithm, X-Amz-Credential, X-Amz-Signature, X-Amz-Date, X-Amz-SignedHeaders, and X-Amz-Expires parameters; %s is missing. Fix: copy the whole presigned URL.", p)
		}
	}
	cred, err := parseCredential(qs.Get("X-Amz-Credential"))
	if err != nil {
		return queryParamsError("Error parsing the X-Amz-Credential parameter: %v.", err)
	}
	if err := q.checkRegion(cred.region); err != nil {
		return err
	}
	t, err := time.Parse(amzDateFormat, qs.Get("X-Amz-Date"))
	if err != nil {
		return queryParamsError("X-Amz-Date must be in the ISO8601 Long Format \"yyyyMMdd'T'HHmmss'Z'\".")
	}
	if cred.date != t.Format("20060102") {
		return queryParamsError("The X-Amz-Credential date %s is not the X-Amz-Date date %s.", cred.date, t.Format("20060102"))
	}
	exp, err := strconv.ParseInt(qs.Get("X-Amz-Expires"), 10, 64)
	if err != nil || exp < 0 {
		return queryParamsError("X-Amz-Expires should be a number of seconds.")
	}
	maxExp := SetPresignMaxExpiry.Get(q.g.cfg, chain)
	if time.Duration(exp)*time.Second > maxExp {
		return queryParamsError("X-Amz-Expires must be less than %d seconds (setting s3.gateway.presign.max_expiry). Fix: presign with a shorter expiry.", int64(maxExp/time.Second))
	}
	now := q.g.now()
	if t.Sub(now) > SetMaxSkew.Get(q.g.cfg, chain) {
		return errAccessDenied("Request is not valid yet: the presigned URL starts at %s. Why: the signer's clock is ahead. Fix: sync the clock of the machine that made the URL.", t.Format(time.RFC3339))
	}
	if now.After(t.Add(time.Duration(exp) * time.Second)) {
		return errAccessDenied("Request has expired: the presigned URL expired at %s. Fix: make a new presigned URL (the bucket panel's Share, or POST /v1/environments/{env}/buckets/{id}/presign).", t.Add(time.Duration(exp)*time.Second).UTC().Format(time.RFC3339))
	}
	signed := strings.Split(qs.Get("X-Amz-SignedHeaders"), ";")
	if err := validSignedHeaders(signed); err != nil {
		return queryParamsError("X-Amz-SignedHeaders: %v.", err)
	}
	payload := unsignedPayload
	if v := qs.Get("X-Amz-Content-Sha256"); v != "" {
		payload = v
	} else if slices.Contains(signed, "x-amz-content-sha256") && r.Header.Get("x-amz-content-sha256") != "" {
		payload = r.Header.Get("x-amz-content-sha256")
	}
	if payload != unsignedPayload && (len(payload) != 64 || !isHex(payload)) {
		return errInvalidArgument("a presigned URL's payload hash must be UNSIGNED-PAYLOAD or a hex sha256; got %q.", payload)
	}
	k, err := q.lookupKey(cred.accessKey)
	if err != nil {
		return err
	}
	key := signingKey(k.Secret, cred.date, cred.region, "s3")
	creq := canonicalRequest(r.Method, r.URL.Path, canonicalQuery(qs, "X-Amz-Signature"), signed, requestHeader(r), payload)
	sig := signature(key, stringToSign(qs.Get("X-Amz-Date"), cred.scope(), creq))
	if subtle.ConstantTimeCompare([]byte(sig), []byte(qs.Get("X-Amz-Signature"))) != 1 {
		q.g.log.Debug("s3 presign signature mismatch", "id", q.id, "canonical", creq)
		return errSignatureMismatch
	}
	q.auth = &authInfo{key: k, presigned: true, payload: payload}
	return nil
}

// ---- authorization ----

func (q *req) authorize(write bool) error {
	k := q.auth.key
	if q.bucket == "" { // ListBuckets
		if k == nil {
			return errAccessDenied("Anonymous users cannot list buckets. Fix: sign the request with a bucket key.")
		}
		return nil
	}
	if k != nil && k.Bucket != q.bucket {
		return errAccessDenied("Access Denied: this key belongs to bucket %q, not %q. Why: Kild keys are scoped to one bucket. Fix: use bucket %q with this key, or create a key for %q in its Keys tab.", k.Bucket, q.bucket, k.Bucket, q.bucket)
	}
	if q.g.res == nil {
		return errf(http.StatusServiceUnavailable, "ServiceUnavailable", "The S3 gateway has no bucket resolver yet. Fix: wait for the server to finish starting.")
	}
	b, err := q.lookupBucket()
	if errors.Is(err, ErrNoBucket) || err == nil && b == nil {
		if q.op == "CreateBucket" {
			return errAccessDenied("Buckets are created in Kild, not through S3. Fix: add a bucket on the canvas (or `kild buckets create`) and use its S3 name.")
		}
		return errf(http.StatusNotFound, "NoSuchBucket", "The specified bucket does not exist: %q. Why: it was never created, or it was deleted. Fix: check the bucket's S3 name in Kild (BUCKET variable of the bucket resource).", q.bucket)
	}
	if err != nil {
		q.g.log.Warn("s3 bucket lookup failed", "id", q.id, "err", err)
		return errf(http.StatusServiceUnavailable, "ServiceUnavailable", "Kild could not look up bucket %q right now: %v. Fix: retry; if it persists, check the server log.", q.bucket, err)
	}
	q.b = b
	switch {
	case k == nil:
		why, fix := b.AnonymousDenied(q.op, q.key, q.r.URL.Query().Get("prefix"))
		if why == "" && !SetPublicAllowed.Get(q.g.cfg, chain) {
			why, fix = "public buckets are turned off on this Kild (setting s3.gateway.public.allowed)", "sign the request with a bucket key, or ask an admin to turn that setting on"
		}
		if why != "" {
			return errAccessDenied("Access Denied: anonymous %s is not allowed on bucket %q. Why: %s. Fix: %s.", q.op, q.bucket, why, fix)
		}
	case write && k.Permission != PermReadWrite:
		return errAccessDenied("Access Denied: key %s is read-only and %s writes. Fix: use a read-write key, or create one in the bucket's Keys tab.", k.AccessKeyID, q.op)
	}
	return nil
}

// ---- responses ----

func (q *req) writeXML(status int, v any) {
	out, err := xml.Marshal(v)
	if err != nil {
		q.fail(err)
		return
	}
	h := q.w.Header()
	h.Set("Content-Type", "application/xml")
	h.Set("Content-Length", strconv.Itoa(len(xml.Header)+len(out)))
	q.w.WriteHeader(status)
	if q.r.Method != http.MethodHead {
		_, _ = q.w.Write([]byte(xml.Header))
		_, _ = q.w.Write(out)
	}
}

type errorXML struct {
	XMLName    xml.Name `xml:"Error"`
	Code       string   `xml:"Code"`
	Message    string   `xml:"Message"`
	BucketName string   `xml:"BucketName,omitempty"`
	Key        string   `xml:"Key,omitempty"`
	Resource   string   `xml:"Resource"`
	RequestID  string   `xml:"RequestId"`
	HostID     string   `xml:"HostId"`
}

func (q *req) fail(err error) {
	ae := asAPIError(err)
	if ae.Status >= 500 {
		q.g.log.Warn("s3 request failed", "id", q.id, "op", q.op, "code", ae.Code, "err", ae.Message)
	}
	if q.w.status != 0 {
		return // headers already sent
	}
	h := q.w.Header()
	for _, k := range []string{"ETag", "Last-Modified", "Content-Range", "Accept-Ranges"} {
		h.Del(k)
	}
	for k, v := range ae.header {
		h.Set(k, v)
	}
	e := errorXML{Code: ae.Code, Message: ae.Message, Resource: q.r.URL.Path, RequestID: q.id, HostID: q.w.Header().Get("x-amz-id-2")}
	switch ae.Code {
	case "NoSuchBucket", "BucketNotEmpty", "BucketAlreadyOwnedByYou":
		e.BucketName = q.bucket
	case "NoSuchKey":
		e.Key = q.key
	}
	q.writeXML(ae.Status, e)
}

// dispatch runs the operation.
func (q *req) dispatch() error {
	switch q.op {
	case "ListBuckets":
		return q.listBuckets()
	case "HeadBucket":
		q.w.Header().Set("x-amz-bucket-region", q.g.Region())
		q.w.WriteHeader(http.StatusOK)
		return nil
	case "GetBucketLocation":
		q.writeXML(http.StatusOK, struct {
			XMLName xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ LocationConstraint"`
			Region  string   `xml:",chardata"`
		}{Region: q.g.Region()})
		return nil
	case "GetBucketVersioning":
		q.writeXML(http.StatusOK, struct {
			XMLName xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ VersioningConfiguration"`
		}{})
		return nil
	case "GetBucketCors":
		return q.getBucketCORS()
	case "GetBucketPolicy":
		return q.getBucketPolicy()
	case "GetBucketPolicyStatus":
		return q.getBucketPolicyStatus()
	case "CreateBucket":
		return errf(http.StatusConflict, "BucketAlreadyOwnedByYou", "Your previous request to create the named bucket succeeded and you already own it. Why: Kild made bucket %q when it was added on the canvas. Fix: nothing; use it as is.", q.bucket)
	case "ListObjects":
		return q.listObjects(false)
	case "ListObjectsV2":
		return q.listObjects(true)
	case "GetObject":
		return q.getObject(false)
	case "HeadObject":
		return q.getObject(true)
	case "PutObject":
		return q.putObject()
	case "CopyObject":
		return q.copyObject()
	case "DeleteObject":
		return q.deleteObject()
	case "DeleteObjects":
		return q.deleteObjects()
	case "CreateMultipartUpload":
		return q.createMultipart()
	case "UploadPart":
		return q.uploadPart()
	case "UploadPartCopy":
		return q.uploadPartCopy()
	case "CompleteMultipartUpload":
		return q.completeMultipart()
	case "AbortMultipartUpload":
		return q.abortMultipart()
	case "ListParts":
		return q.listParts()
	case "ListMultipartUploads":
		return q.listUploads()
	}
	return errNotImplemented(q.op, "")
}
