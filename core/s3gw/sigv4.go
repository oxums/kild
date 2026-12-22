package s3gw

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// AWS Signature Version 4, as S3 uses it (AWS docs "Authenticating Requests
// (AWS Signature Version 4)"; MinIO cmd/signature-v4.go for server-side checks).

const (
	sigAlgorithm             = "AWS4-HMAC-SHA256"
	unsignedPayload          = "UNSIGNED-PAYLOAD"
	streamingSigned          = "STREAMING-AWS4-HMAC-SHA256-PAYLOAD"
	streamingSignedTrailer   = "STREAMING-AWS4-HMAC-SHA256-PAYLOAD-TRAILER"
	streamingUnsignedTrailer = "STREAMING-UNSIGNED-PAYLOAD-TRAILER"
	emptySHA256              = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	amzDateFormat            = "20060102T150405Z"
	maxPresignExpiry         = 7 * 24 * time.Hour
)

// uriEncode is AWS's UriEncode: every byte but A-Z a-z 0-9 - _ . ~ is
// percent-encoded with upper-case hex; '/' is kept when keepSlash.
func uriEncode(s string, keepSlash bool) string {
	const hexd = "0123456789ABCDEF"
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if 'A' <= c && c <= 'Z' || 'a' <= c && c <= 'z' || '0' <= c && c <= '9' || c == '-' || c == '_' || c == '.' || c == '~' || c == '/' && keepSlash {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(hexd[c>>4])
		b.WriteByte(hexd[c&15])
	}
	return b.String()
}

// canonicalQuery sorts parameters by encoded name then value; skip names a
// parameter left out (X-Amz-Signature on presigned URLs).
func canonicalQuery(q url.Values, skip string) string {
	type kv struct{ k, v string }
	var all []kv
	for k, vs := range q {
		if k == skip {
			continue
		}
		for _, v := range vs {
			all = append(all, kv{uriEncode(k, false), uriEncode(v, false)})
		}
	}
	slices.SortFunc(all, func(a, b kv) int {
		if c := strings.Compare(a.k, b.k); c != 0 {
			return c
		}
		return strings.Compare(a.v, b.v)
	})
	parts := make([]string, len(all))
	for i, p := range all {
		parts[i] = p.k + "=" + p.v
	}
	return strings.Join(parts, "&")
}

// canonicalHeaderValue trims and collapses runs of spaces.
func canonicalHeaderValue(v string) string { return strings.Join(strings.Fields(v), " ") }

// canonicalRequest builds AWS's canonical request. header returns the values
// of a lower-case header name.
func canonicalRequest(method, path, query string, signed []string, header func(string) []string, payload string) string {
	var b strings.Builder
	b.WriteString(method)
	b.WriteByte('\n')
	if path == "" {
		path = "/"
	}
	b.WriteString(uriEncode(path, true))
	b.WriteByte('\n')
	b.WriteString(query)
	b.WriteByte('\n')
	for _, h := range signed {
		vals := header(h)
		for i, v := range vals {
			vals[i] = canonicalHeaderValue(v)
		}
		b.WriteString(h)
		b.WriteByte(':')
		b.WriteString(strings.Join(vals, ","))
		b.WriteByte('\n')
	}
	b.WriteByte('\n')
	b.WriteString(strings.Join(signed, ";"))
	b.WriteByte('\n')
	b.WriteString(payload)
	return b.String()
}

func sha256Hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func hmacSHA256(key []byte, data string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(data))
	return h.Sum(nil)
}

// signingKey derives the SigV4 key for a date (yyyymmdd), region and service.
func signingKey(secret, date, region, service string) []byte {
	k := hmacSHA256([]byte("AWS4"+secret), date)
	k = hmacSHA256(k, region)
	k = hmacSHA256(k, service)
	return hmacSHA256(k, "aws4_request")
}

func stringToSign(amzDate, scope, canonical string) string {
	return sigAlgorithm + "\n" + amzDate + "\n" + scope + "\n" + sha256Hex([]byte(canonical))
}

func signature(key []byte, sts string) string { return hex.EncodeToString(hmacSHA256(key, sts)) }

// requestHeader reads a lower-case header name from a server request,
// including the ones net/http moves out of Header.
func requestHeader(r *http.Request) func(string) []string {
	return func(name string) []string {
		switch name {
		case "host":
			return []string{r.Host}
		case "content-length":
			if v := r.Header.Values("Content-Length"); len(v) > 0 {
				return slices.Clone(v)
			}
			if r.ContentLength >= 0 {
				return []string{strconv.FormatInt(r.ContentLength, 10)}
			}
			return []string{""}
		case "transfer-encoding":
			return []string{strings.Join(r.TransferEncoding, ",")}
		}
		v := slices.Clone(r.Header.Values(name))
		if len(v) == 0 {
			return []string{""}
		}
		return v
	}
}

// credential is the parsed Credential=AKID/date/region/service/aws4_request.
type credential struct {
	accessKey, date, region, service string
}

func (c credential) scope() string {
	return c.date + "/" + c.region + "/" + c.service + "/aws4_request"
}

func parseCredential(s, service string) (credential, error) {
	parts := strings.Split(s, "/")
	if len(parts) < 5 || parts[len(parts)-1] != "aws4_request" {
		return credential{}, errors.New("the Credential must be <access key id>/<yyyymmdd>/<region>/" + service + "/aws4_request")
	}
	n := len(parts)
	c := credential{accessKey: strings.Join(parts[:n-4], "/"), date: parts[n-4], region: parts[n-3], service: parts[n-2]}
	if c.accessKey == "" {
		return c, errors.New("the Credential has no access key id")
	}
	if _, err := time.Parse("20060102", c.date); err != nil {
		return c, fmt.Errorf("the Credential's date %q is not yyyymmdd", c.date)
	}
	if c.service != service {
		return c, fmt.Errorf("the Credential names service %q; this address only accepts requests signed for service %s", c.service, service)
	}
	return c, nil
}

// authHeader is the parsed Authorization header.
type authHeader struct {
	cred      credential
	signed    []string
	signature string
}

func parseAuthHeader(v, service string) (authHeader, error) {
	var a authHeader
	rest, ok := strings.CutPrefix(v, sigAlgorithm)
	if !ok {
		return a, errors.New("the Authorization header must start with " + sigAlgorithm)
	}
	fields := map[string]string{}
	for _, f := range strings.Split(rest, ",") {
		k, val, ok := strings.Cut(strings.TrimSpace(f), "=")
		if ok {
			fields[strings.TrimSpace(k)] = strings.TrimSpace(val)
		}
	}
	var err error
	if fields["Credential"] == "" || fields["SignedHeaders"] == "" || fields["Signature"] == "" {
		return a, errors.New("the Authorization header must carry Credential=, SignedHeaders= and Signature=")
	}
	if a.cred, err = parseCredential(fields["Credential"], service); err != nil {
		return a, err
	}
	a.signed = strings.Split(fields["SignedHeaders"], ";")
	a.signature = fields["Signature"]
	return a, nil
}

func validSignedHeaders(h []string) error {
	if !slices.Contains(h, "host") {
		return errors.New("SignedHeaders must include host")
	}
	if !slices.IsSorted(h) {
		return errors.New("SignedHeaders must be sorted and lower-case")
	}
	for _, n := range h {
		if n == "" || n != strings.ToLower(n) {
			return errors.New("SignedHeaders must be sorted and lower-case")
		}
	}
	return nil
}

// PresignInput describes a presigned URL to make.
type PresignInput struct {
	Key      Key
	Endpoint string // gateway base URL, e.g. https://s3.example.com
	Region   string // Gateway.Region()
	Bucket   string
	Object   string
	Method   string // GET, PUT, HEAD or DELETE
	Expires  time.Duration
	Now      time.Time   // zero: time.Now()
	Query    url.Values  // extra signed parameters, e.g. response-content-disposition
	Headers  http.Header // extra signed headers the client must send as is
}

// Presign returns a presigned URL (SigV4 query auth, UNSIGNED-PAYLOAD):
// path-style, or virtual-host style when Endpoint's host starts with "<Bucket>.".
func Presign(in PresignInput) (string, error) {
	switch {
	case in.Key.AccessKeyID == "" || in.Key.Secret == "":
		return "", errors.New("presign: the key has no access key id or secret")
	case in.Bucket == "":
		return "", errors.New("presign: no bucket")
	case in.Region == "":
		return "", errors.New("presign: no region (pass Gateway.Region())")
	case in.Expires < time.Second || in.Expires > maxPresignExpiry:
		return "", fmt.Errorf("presign: expiry %s is outside 1s–7d (S3's limit); the usual default is setting s3.gateway.presign.default_expiry", in.Expires)
	}
	method := strings.ToUpper(in.Method)
	if method == "" {
		method = http.MethodGet
	}
	switch method {
	case http.MethodGet, http.MethodPut, http.MethodHead, http.MethodDelete:
	default:
		return "", fmt.Errorf("presign: method %q is not GET, PUT, HEAD or DELETE", in.Method)
	}
	u, err := url.Parse(in.Endpoint)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "", fmt.Errorf("presign: endpoint %q is not an http(s) URL like https://s3.example.com", in.Endpoint)
	}
	now := in.Now
	if now.IsZero() {
		now = time.Now()
	}
	now = now.UTC()
	cred := credential{accessKey: in.Key.AccessKeyID, date: now.Format("20060102"), region: in.Region, service: "s3"}
	path := "/" + in.Bucket
	if strings.HasPrefix(strings.ToLower(u.Host), in.Bucket+".") {
		path = "" // virtual-host style endpoint: https://<bucket>.<s3.gateway.host>
	}
	if in.Object != "" {
		path += "/" + in.Object
	}
	if path == "" {
		path = "/"
	}
	signed := []string{"host"}
	hdr := map[string][]string{"host": {u.Host}}
	for k, v := range in.Headers {
		lk := strings.ToLower(k)
		if lk != "host" {
			signed = append(signed, lk)
			hdr[lk] = v
		}
	}
	slices.Sort(signed)
	q := url.Values{}
	for k, v := range in.Query {
		q[k] = slices.Clone(v)
	}
	q.Set("X-Amz-Algorithm", sigAlgorithm)
	q.Set("X-Amz-Credential", cred.accessKey+"/"+cred.scope())
	q.Set("X-Amz-Date", now.Format(amzDateFormat))
	q.Set("X-Amz-Expires", strconv.Itoa(int(in.Expires/time.Second)))
	q.Set("X-Amz-SignedHeaders", strings.Join(signed, ";"))
	query := canonicalQuery(q, "")
	creq := canonicalRequest(method, path, query, signed, func(n string) []string { return slices.Clone(hdr[n]) }, unsignedPayload)
	sig := signature(signingKey(in.Key.Secret, cred.date, cred.region, "s3"), stringToSign(now.Format(amzDateFormat), cred.scope(), creq))
	return u.Scheme + "://" + u.Host + uriEncode(path, true) + "?" + query + "&X-Amz-Signature=" + sig, nil
}
