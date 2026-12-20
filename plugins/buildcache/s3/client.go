package s3

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/md5" //nolint:gosec // S3 requires Content-MD5 on DeleteObjects; not used for security
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// client is a minimal S3 client: the few calls bc/s3 needs, signed with AWS
// Signature Version 4 (https://docs.aws.amazon.com/IAM/latest/UserGuide/reference_sigv-create-signed-request.html).
// No SDK, so the binary takes no new dependencies.
type client struct {
	endpoint                   *url.URL // scheme and host
	region, bucket             string
	accessKey, secret, session string
	pathStyle                  bool
	hc                         *http.Client // with the request timeout
	stream                     *http.Client // tool cache blobs: no total timeout, only for the response headers
	now                        func() time.Time
}

// endpointURL returns the endpoint to talk to: the configured one, or AWS's
// regional endpoint when it is empty.
func endpointURL(endpoint, region string) (*url.URL, error) {
	if endpoint == "" {
		endpoint = "https://s3." + region + ".amazonaws.com"
	}
	u, err := url.Parse(endpoint)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("endpoint %q is not an http(s) URL: use the form https://host[:port], for example http://127.0.0.1:9000 for MinIO or https://<account>.r2.cloudflarestorage.com for R2, or leave it empty for AWS", endpoint)
	}
	if strings.Trim(u.Path, "/") != "" || u.RawQuery != "" {
		return nil, fmt.Errorf("endpoint %q has a path or query: give only scheme://host[:port]; the bucket goes in the bucket setting", endpoint)
	}
	return &url.URL{Scheme: u.Scheme, Host: u.Host}, nil
}

// uriEncode is SigV4's URI encoding: everything but unreserved characters is
// percent-encoded (uppercase hex); '/' too unless keepSlash.
func uriEncode(s string, keepSlash bool) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if 'A' <= ch && ch <= 'Z' || 'a' <= ch && ch <= 'z' || '0' <= ch && ch <= '9' || ch == '-' || ch == '_' || ch == '.' || ch == '~' || ch == '/' && keepSlash {
			b.WriteByte(ch)
		} else {
			fmt.Fprintf(&b, "%%%02X", ch)
		}
	}
	return b.String()
}

func canonicalQuery(q url.Values) string {
	parts := make([]string, 0, len(q))
	for k, vs := range q {
		for _, v := range vs {
			parts = append(parts, uriEncode(k, false)+"="+uriEncode(v, false))
		}
	}
	sort.Strings(parts)
	return strings.Join(parts, "&")
}

func hmacSHA256(key []byte, s string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(s))
	return h.Sum(nil)
}

func sha256Hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// sign adds X-Amz-Date and Authorization to req. It signs host and every
// x-amz-*, content-md5 and content-type header already set; payloadHash is
// the hex SHA-256 of the body. The URL's path must be in its escaped form
// (RawPath or a path that needs no escaping).
func sign(req *http.Request, accessKey, secret, region, service string, t time.Time, payloadHash string) {
	t = t.UTC()
	amzDate := t.Format("20060102T150405Z")
	day := t.Format("20060102")
	req.Header.Set("X-Amz-Date", amzDate)
	host := req.Host
	if host == "" {
		host = req.URL.Host
	}
	headers := map[string]string{"host": host}
	for k, vs := range req.Header {
		lk := strings.ToLower(k)
		if strings.HasPrefix(lk, "x-amz-") || lk == "content-md5" || lk == "content-type" {
			headers[lk] = strings.Join(strings.Fields(strings.Join(vs, ",")), " ")
		}
	}
	names := make([]string, 0, len(headers))
	for k := range headers {
		names = append(names, k)
	}
	sort.Strings(names)
	var canonHeaders strings.Builder
	for _, k := range names {
		canonHeaders.WriteString(k + ":" + headers[k] + "\n")
	}
	signed := strings.Join(names, ";")
	path := req.URL.EscapedPath()
	if path == "" {
		path = "/"
	}
	canonical := strings.Join([]string{req.Method, path, canonicalQuery(req.URL.Query()), canonHeaders.String(), signed, payloadHash}, "\n")
	scope := day + "/" + region + "/" + service + "/aws4_request"
	toSign := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + sha256Hex([]byte(canonical))
	key := hmacSHA256(hmacSHA256(hmacSHA256(hmacSHA256([]byte("AWS4"+secret), day), region), service), "aws4_request")
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+accessKey+"/"+scope+", SignedHeaders="+signed+", Signature="+hex.EncodeToString(hmacSHA256(key, toSign)))
}

// s3Error is S3's XML error body.
type s3Error struct {
	Status  int
	Code    string `xml:"Code"`
	Message string `xml:"Message"`
}

func (e *s3Error) Error() string { return e.Code + ": " + e.Message }

// do sends a signed request for key ("" = the bucket itself) with a small body.
func (c *client) do(ctx context.Context, method, key string, q url.Values, body []byte, hdr http.Header) (*http.Response, error) {
	return c.send(ctx, c.hc, method, key, q, bytes.NewReader(body), int64(len(body)), sha256Hex(body), hdr)
}

// send sends a signed request whose body is length bytes hashing to hash
// (hex SHA-256: S3 refuses a body that does not match it).
func (c *client) send(ctx context.Context, hc *http.Client, method, key string, q url.Values, body io.Reader, length int64, hash string, hdr http.Header) (*http.Response, error) {
	u := *c.endpoint
	path := "/" + key
	if c.pathStyle {
		path = "/" + c.bucket + path
	} else {
		u.Host = c.bucket + "." + u.Host
	}
	u.Path, u.RawPath = path, uriEncode(path, true)
	u.RawQuery = canonicalQuery(q) // on the wire exactly as signed
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return nil, err
	}
	req.ContentLength = length
	if length == 0 {
		req.Body = http.NoBody
	}
	for k, vs := range hdr {
		req.Header[k] = vs
	}
	req.Header.Set("X-Amz-Content-Sha256", hash)
	if c.session != "" {
		req.Header.Set("X-Amz-Security-Token", c.session)
	}
	sign(req, c.accessKey, c.secret, c.region, "s3", c.now(), hash)
	res, err := hc.Do(req)
	if err != nil {
		return nil, c.netErr(err)
	}
	if res.StatusCode >= 300 {
		defer drain(res)
		e := &s3Error{Status: res.StatusCode}
		if method != http.MethodHead {
			_ = xml.NewDecoder(io.LimitReader(res.Body, 1<<16)).Decode(e) // no XML: the status says enough
		}
		if e.Code == "" {
			e.Code = strconv.Itoa(res.StatusCode)
			e.Message = res.Status
		}
		return nil, e
	}
	return res, nil
}

func drain(res *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 1<<16))
	_ = res.Body.Close()
}

func (c *client) netErr(err error) error {
	hint := "check that the endpoint is right and reachable from this machine"
	switch {
	case errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "Client.Timeout"):
		hint = "it did not answer in time: check that it is up, or raise requestTimeoutSeconds"
	case strings.Contains(err.Error(), "no such host"):
		hint = "the host name does not resolve: check the endpoint and bucket (with path-style off, the bucket becomes part of the host name) and this machine's DNS"
	case strings.Contains(err.Error(), "server gave HTTP response to HTTPS client"):
		hint = "it speaks plain HTTP: start the endpoint with http://"
	}
	return fmt.Errorf("could not reach S3 at %s: %w. %s", c.endpoint, err, hint)
}

// explain turns an S3 failure into what to change.
func (c *client) explain(action string, err error) error {
	var e *s3Error
	if !errors.As(err, &e) {
		return fmt.Errorf("%s: %w", action, err)
	}
	hint := ""
	switch e.Code {
	case "SignatureDoesNotMatch":
		hint = "the secret access key is wrong: fix secretAccessKey (copy it again, without spaces)"
	case "InvalidAccessKeyId":
		hint = "the access key id is unknown to this endpoint: fix accessKeyId, and check that the endpoint and region belong to the account that issued it"
	case "ExpiredToken", "InvalidToken", "TokenRefreshRequired":
		hint = "the session token expired or is invalid: set a fresh sessionToken, or clear it when using long-lived keys"
	case "NoSuchBucket", "404":
		hint = fmt.Sprintf("the bucket %q does not exist: create it (aws s3 mb s3://%s, or mc mb <alias>/%s for MinIO, or in the provider's console), or fix the bucket setting", c.bucket, c.bucket, c.bucket)
	case "RequestTimeTooSkewed":
		hint = "this machine's clock is off by more than 15 minutes: sync the host clock (`timedatectl set-ntp true`)"
	case "AuthorizationHeaderMalformed", "PermanentRedirect", "IllegalLocationConstraintException", "301":
		hint = fmt.Sprintf("the region %q is not the bucket's region: set region to the bucket's region (auto for R2)", c.region)
	case "AccessDenied", "403":
		hint = "the key may not do this: grant it s3:ListBucket, s3:GetObject, s3:PutObject and s3:DeleteObject on the bucket and its objects"
	}
	if hint == "" {
		return fmt.Errorf("%s: S3 answered %d %s", action, e.Status, e.Error())
	}
	return fmt.Errorf("%s: S3 answered %d %s. Why: %s", action, e.Status, e.Error(), hint)
}

type object struct {
	Key          string    `xml:"Key"`
	Size         int64     `xml:"Size"`
	LastModified time.Time `xml:"LastModified"`
}

// list returns every object under prefix (ListObjectsV2, following
// continuation tokens).
func (c *client) list(ctx context.Context, prefix string) ([]object, error) {
	var out []object
	token := ""
	for {
		q := url.Values{"list-type": {"2"}, "prefix": {prefix}}
		if token != "" {
			q.Set("continuation-token", token)
		}
		res, err := c.do(ctx, http.MethodGet, "", q, nil, nil)
		if err != nil {
			return nil, c.explain("list the cache objects under "+prefix, err)
		}
		var page struct {
			Contents              []object `xml:"Contents"`
			IsTruncated           bool     `xml:"IsTruncated"`
			NextContinuationToken string   `xml:"NextContinuationToken"`
		}
		err = xml.NewDecoder(res.Body).Decode(&page)
		drain(res)
		if err != nil {
			return nil, fmt.Errorf("read the object list from %s: %w", c.endpoint, err)
		}
		out = append(out, page.Contents...)
		if !page.IsTruncated || page.NextContinuationToken == "" {
			return out, nil
		}
		token = page.NextContinuationToken
	}
}

// get reads a small object; a missing one gives nil, nil.
func (c *client) get(ctx context.Context, key string) ([]byte, error) {
	res, err := c.do(ctx, http.MethodGet, key, nil, nil, nil)
	var e *s3Error
	if errors.As(err, &e) && e.Code == "NoSuchKey" {
		return nil, nil
	}
	if err != nil {
		return nil, c.explain("read "+key, err)
	}
	defer drain(res)
	return io.ReadAll(io.LimitReader(res.Body, 1<<20))
}

func (c *client) put(ctx context.Context, key string, body []byte) error {
	res, err := c.do(ctx, http.MethodPut, key, nil, body, http.Header{"Content-Type": {"application/json"}})
	if err != nil {
		return c.explain("write "+key, err)
	}
	drain(res)
	return nil
}

// deleteKeys removes keys with DeleteObjects, 1000 at a time (S3's limit).
func (c *client) deleteKeys(ctx context.Context, keys []string) error {
	for len(keys) > 0 {
		n := min(len(keys), 1000)
		var b bytes.Buffer
		b.WriteString(`<Delete xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Quiet>true</Quiet>`)
		for _, k := range keys[:n] {
			b.WriteString("<Object><Key>")
			_ = xml.EscapeText(&b, []byte(k)) // a bytes.Buffer never fails
			b.WriteString("</Key></Object>")
		}
		b.WriteString("</Delete>")
		sum := md5.Sum(b.Bytes()) //nolint:gosec // required by the API, not for security
		res, err := c.do(ctx, http.MethodPost, "", url.Values{"delete": {""}}, b.Bytes(),
			http.Header{"Content-Md5": {base64.StdEncoding.EncodeToString(sum[:])}, "Content-Type": {"application/xml"}})
		if err != nil {
			return c.explain("delete cache objects", err)
		}
		var out struct {
			Errors []struct {
				Key     string `xml:"Key"`
				Code    string `xml:"Code"`
				Message string `xml:"Message"`
			} `xml:"Error"`
		}
		err = xml.NewDecoder(res.Body).Decode(&out)
		drain(res)
		if err != nil && !errors.Is(err, io.EOF) {
			return fmt.Errorf("read the delete result from %s: %w", c.endpoint, err)
		}
		if len(out.Errors) > 0 {
			e := out.Errors[0]
			return c.explain("delete "+e.Key, &s3Error{Status: 200, Code: e.Code, Message: fmt.Sprintf("%s (%d of %d objects failed)", e.Message, len(out.Errors), n)})
		}
		keys = keys[n:]
	}
	return nil
}
