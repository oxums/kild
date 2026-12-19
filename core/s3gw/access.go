package s3gw

import (
	"encoding/json"
	"encoding/xml"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Per-bucket public access and CORS (D164). A bucket's resource config holds
// both; the resolver hands them to the gateway on Bucket. Semantics follow S3:
// anonymous reads need s3:GetObject (objects) and, separately, s3:ListBucket
// (listing), optionally limited to key prefixes, as MinIO's
// `mc anonymous set download alias/bucket/prefix` does; CORS rules are
// evaluated in order and the first rule whose origin, method and requested
// headers all match answers, as S3 and R2 do.

// CORSRule is one rule of a bucket's CORS configuration, as S3's
// CORSConfiguration (PutBucketCors) defines it.
type CORSRule struct {
	ID             string   `json:"id,omitempty" xml:"ID,omitempty" maxLength:"255" doc:"Optional name of the rule."`
	AllowedOrigins []string `json:"allowedOrigins" xml:"AllowedOrigin" doc:"Origins (scheme://host[:port]) browsers may call from; each may hold one * (https://*.example.com), and * alone is any origin."`
	AllowedMethods []string `json:"allowedMethods" xml:"AllowedMethod" doc:"GET, PUT, POST, DELETE or HEAD."`
	AllowedHeaders []string `json:"allowedHeaders,omitempty" xml:"AllowedHeader" doc:"Request headers a preflight may ask for; each may hold one *."`
	ExposeHeaders  []string `json:"exposeHeaders,omitempty" xml:"ExposeHeader" doc:"Response headers scripts may read (ETag for multipart uploads)."`
	MaxAgeSeconds  *int     `json:"maxAgeSeconds,omitempty" xml:"MaxAgeSeconds,omitempty" minimum:"0" doc:"How long browsers may cache the preflight answer; absent: setting s3.gateway.cors.max_age."`
}

var corsMethods = []string{http.MethodGet, http.MethodPut, http.MethodPost, http.MethodDelete, http.MethodHead}

// wildMatch matches s against pattern, which holds at most one *, ignoring case.
func wildMatch(pattern, s string) bool {
	pattern, s = strings.ToLower(pattern), strings.ToLower(s)
	pre, suf, star := strings.Cut(pattern, "*")
	if !star {
		return pattern == s
	}
	return len(s) >= len(pre)+len(suf) && strings.HasPrefix(s, pre) && strings.HasSuffix(s, suf)
}

// MatchCORS is the first rule that lets origin send method with the request
// headers, or nil.
func MatchCORS(rules []CORSRule, origin, method string, headers []string) *CORSRule {
	for i := range rules {
		r := &rules[i]
		if !slices.ContainsFunc(r.AllowedOrigins, func(p string) bool { return wildMatch(p, origin) }) ||
			!slices.ContainsFunc(r.AllowedMethods, func(m string) bool { return strings.EqualFold(m, method) }) {
			continue
		}
		ok := true
		for _, h := range headers {
			if !slices.ContainsFunc(r.AllowedHeaders, func(p string) bool { return wildMatch(p, h) }) {
				ok = false
				break
			}
		}
		if ok {
			return r
		}
	}
	return nil
}

// ValidateCORS checks rules the way PutBucketCors does, with Kild's fixes in
// the messages. limit is the most rules a bucket may have.
func ValidateCORS(rules []CORSRule, limit int) error {
	if len(rules) > limit {
		return fmt.Errorf("%d cors rules, over the limit of %d (setting s3.gateway.cors.max_rules); merge rules that share origins", len(rules), limit)
	}
	for i, r := range rules {
		at := fmt.Sprintf("cors rule %d", i+1)
		if r.ID != "" {
			at += fmt.Sprintf(" (%s)", r.ID)
		}
		if len(r.ID) > 255 {
			return fmt.Errorf("%s: the id is %d characters, over S3's 255", at, len(r.ID))
		}
		if len(r.AllowedOrigins) == 0 {
			return fmt.Errorf("%s: no allowed origin; add one like https://app.example.com, or * for any origin", at)
		}
		if len(r.AllowedMethods) == 0 {
			return fmt.Errorf("%s: no allowed method; add GET (reads) and PUT (uploads) as needed", at)
		}
		for _, o := range r.AllowedOrigins {
			if err := checkOrigin(o); err != nil {
				return fmt.Errorf("%s: %w", at, err)
			}
		}
		for _, m := range r.AllowedMethods {
			if !slices.Contains(corsMethods, m) {
				return fmt.Errorf("%s: method %q is not one of GET, PUT, POST, DELETE, HEAD (uppercase, as S3 requires)", at, m)
			}
		}
		for _, h := range r.AllowedHeaders {
			if strings.TrimSpace(h) == "" || strings.Count(h, "*") > 1 {
				return fmt.Errorf("%s: allowed header %q must be a header name with at most one * (e.g. x-amz-*, or * for any)", at, h)
			}
		}
		for _, h := range r.ExposeHeaders {
			if strings.TrimSpace(h) == "" || strings.Contains(h, "*") {
				return fmt.Errorf("%s: expose header %q must be a header name without * (S3 refuses wildcards there), e.g. ETag", at, h)
			}
		}
		if r.MaxAgeSeconds != nil && *r.MaxAgeSeconds < 0 {
			return fmt.Errorf("%s: max age %d is negative; use 0 to make browsers ask every time", at, *r.MaxAgeSeconds)
		}
	}
	return nil
}

func checkOrigin(o string) error {
	if o == "*" {
		return nil
	}
	if strings.Count(o, "*") > 1 {
		return fmt.Errorf("origin %q has more than one *; S3 allows one (https://*.example.com)", o)
	}
	scheme, rest, ok := strings.Cut(o, "://")
	if !ok || scheme == "" || rest == "" {
		return fmt.Errorf("origin %q is not scheme://host[:port]; write it like https://app.example.com", o)
	}
	if strings.ContainsAny(rest, "/?#") {
		return fmt.Errorf("origin %q has a path; an origin is only scheme://host[:port] (browsers send no path), so drop everything after the host", o)
	}
	return nil
}

// ValidatePrefixes checks a bucket's public prefixes; limit is the most it may have.
func ValidatePrefixes(prefixes []string, limit int) error {
	if len(prefixes) > limit {
		return fmt.Errorf("%d public prefixes, over the limit of %d (setting s3.gateway.public.max_prefixes); make the bucket public as a whole, or move public files under fewer folders", len(prefixes), limit)
	}
	for _, p := range prefixes {
		switch {
		case p == "":
			return fmt.Errorf("an empty public prefix would make the whole bucket public; remove it and leave the list empty for that")
		case strings.HasPrefix(p, "/"):
			return fmt.Errorf("public prefix %q starts with /; S3 keys have no leading slash, write %q", p, strings.TrimLeft(p, "/"))
		case len(p) > 1024:
			return fmt.Errorf("public prefix %q is longer than S3's 1024-byte key limit", p[:40]+"…")
		}
	}
	return nil
}

func underAny(key string, prefixes []string) bool {
	return len(prefixes) == 0 || slices.ContainsFunc(prefixes, func(p string) bool { return strings.HasPrefix(key, p) })
}

// AnonymousDenied says why an unsigned request may not run op on b ("" when
// it may): listPrefix is a listing's prefix parameter.
func (b *Bucket) AnonymousDenied(op, key, listPrefix string) (why, fix string) {
	if !b.PublicRead {
		return "the request is unsigned and the bucket is not public", "sign the request with a bucket key, or turn on Public read in the bucket's Access tab"
	}
	switch op {
	case "HeadBucket", "GetBucketLocation":
		return "", ""
	case "GetObject", "HeadObject":
		if !underAny(key, b.PublicPrefixes) {
			return fmt.Sprintf("only keys under %s are public", strings.Join(b.PublicPrefixes, ", ")), "sign the request with a bucket key, or add the object's folder to the public prefixes in the bucket's Access tab"
		}
		return "", ""
	case "ListObjects", "ListObjectsV2":
		if !b.PublicList {
			return "the bucket is public for reading objects, but listing is off", "sign the request with a bucket key, or turn on Public listing in the bucket's Access tab (anyone could then see every key name)"
		}
		if !underAny(listPrefix, b.PublicPrefixes) {
			return fmt.Sprintf("only keys under %s are public, and the listing's prefix %q is outside them", strings.Join(b.PublicPrefixes, ", "), listPrefix), "list with prefix= one of the public prefixes, or sign the request"
		}
		return "", ""
	}
	return "public buckets allow anonymous reads only", "sign the request with a bucket key that may " + op
}

// ---- CORS answers ----

func splitHeaderList(v string) []string {
	var out []string
	for h := range strings.SplitSeq(v, ",") {
		if h = strings.TrimSpace(h); h != "" {
			out = append(out, h)
		}
	}
	return out
}

// bucketCORS answers CORS for a bucket with rules of its own (S3 semantics):
// no matching rule means no CORS headers, and a refused preflight.
func (g *Gateway) bucketCORS(q *req, b *Bucket, origin string, preflight bool) bool {
	r, h := q.r, q.w.Header()
	method := r.Method
	var asked []string
	if preflight {
		q.op = "OPTIONS"
		method = r.Header.Get("Access-Control-Request-Method")
		if method == "" {
			q.fail(errf(http.StatusBadRequest, "BadRequest", "Insufficient information. Access-Control-Request-Method header needed."))
			return true
		}
		h.Add("Vary", "Access-Control-Request-Method")
		h.Add("Vary", "Access-Control-Request-Headers")
		asked = splitHeaderList(r.Header.Get("Access-Control-Request-Headers"))
	}
	rule := MatchCORS(b.CORS, origin, method, asked)
	if rule == nil {
		if preflight {
			hdrs := ""
			if len(asked) > 0 {
				hdrs = " and headers " + strings.Join(asked, ", ")
			}
			q.fail(errf(http.StatusForbidden, "AccessForbidden", "CORSResponse: This CORS request is not allowed. Why: no CORS rule of bucket %q allows origin %s with %s%s. "+
				"Fix: add or widen a rule in the bucket's Access tab (CORS), or PUT /v1/environments/{env}/buckets/{id}/access with the rules.", b.Name, origin, method, hdrs))
		}
		return preflight
	}
	if slices.Contains(rule.AllowedOrigins, "*") {
		h.Set("Access-Control-Allow-Origin", "*")
	} else {
		h.Set("Access-Control-Allow-Origin", origin)
		h.Set("Access-Control-Allow-Credentials", "true")
	}
	if len(rule.ExposeHeaders) > 0 {
		h.Set("Access-Control-Expose-Headers", strings.Join(rule.ExposeHeaders, ", "))
	}
	if !preflight {
		return false
	}
	h.Set("Access-Control-Allow-Methods", strings.Join(rule.AllowedMethods, ", "))
	if len(asked) > 0 {
		h.Set("Access-Control-Allow-Headers", strings.Join(asked, ", "))
	}
	age := int(SetCORSMaxAge.Get(g.cfg, chain) / time.Second)
	if rule.MaxAgeSeconds != nil {
		age = *rule.MaxAgeSeconds
	}
	h.Set("Access-Control-Max-Age", strconv.Itoa(age))
	q.w.WriteHeader(http.StatusOK)
	return true
}

// ---- bucket subresources ----

type corsConfigXML struct {
	XMLName xml.Name   `xml:"http://s3.amazonaws.com/doc/2006-03-01/ CORSConfiguration"`
	Rules   []CORSRule `xml:"CORSRule"`
}

func (q *req) getBucketCORS() error {
	if len(q.b.CORS) == 0 {
		return errf(http.StatusNotFound, "NoSuchCORSConfiguration", "The CORS configuration does not exist. Why: bucket %q has no CORS rules of its own, so setting s3.gateway.cors.origins applies. Fix: add rules in the bucket's Access tab.", q.bucket)
	}
	q.writeXML(http.StatusOK, corsConfigXML{Rules: q.b.CORS})
	return nil
}

// public reports whether anonymous reads of b are served right now.
func (g *Gateway) public(b *Bucket) bool { return b.PublicRead && SetPublicAllowed.Get(g.cfg, chain) }

func (q *req) getBucketPolicyStatus() error {
	q.writeXML(http.StatusOK, struct {
		XMLName  xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ PolicyStatus"`
		IsPublic bool     `xml:"IsPublic"`
	}{IsPublic: q.g.public(q.b)})
	return nil
}

// PolicyOf is the bucket policy equivalent to b's public access (what
// `mc anonymous get-json` and the aws CLI's get-bucket-policy show), or nil
// when it is private.
func PolicyOf(b *Bucket) map[string]any {
	if !b.PublicRead {
		return nil
	}
	everyone := map[string]any{"AWS": []string{"*"}}
	objects := []string{"arn:aws:s3:::" + b.Name + "/*"}
	if len(b.PublicPrefixes) > 0 {
		objects = objects[:0]
		for _, p := range b.PublicPrefixes {
			objects = append(objects, "arn:aws:s3:::"+b.Name+"/"+p+"*")
		}
	}
	st := []map[string]any{
		{"Sid": "KildPublicBucket", "Effect": "Allow", "Principal": everyone, "Action": []string{"s3:GetBucketLocation"}, "Resource": []string{"arn:aws:s3:::" + b.Name}},
		{"Sid": "KildPublicRead", "Effect": "Allow", "Principal": everyone, "Action": []string{"s3:GetObject"}, "Resource": objects},
	}
	if b.PublicList {
		list := map[string]any{"Sid": "KildPublicList", "Effect": "Allow", "Principal": everyone, "Action": []string{"s3:ListBucket"}, "Resource": []string{"arn:aws:s3:::" + b.Name}}
		if len(b.PublicPrefixes) > 0 {
			pp := make([]string, len(b.PublicPrefixes))
			for i, p := range b.PublicPrefixes {
				pp[i] = p + "*"
			}
			list["Condition"] = map[string]any{"StringLike": map[string]any{"s3:prefix": pp}}
		}
		st = append(st, list)
	}
	return map[string]any{"Version": "2012-10-17", "Statement": st}
}

func (q *req) getBucketPolicy() error {
	p := PolicyOf(q.b)
	if p == nil {
		return errf(http.StatusNotFound, "NoSuchBucketPolicy", "The bucket policy does not exist. Why: bucket %q is private; Kild keeps public access as the bucket's Public read setting, not a policy. Fix: turn on Public read in the bucket's Access tab if anonymous reads are wanted.", q.bucket)
	}
	out, err := json.Marshal(p)
	if err != nil {
		return err
	}
	h := q.w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Content-Length", strconv.Itoa(len(out)))
	q.w.WriteHeader(http.StatusOK)
	if q.r.Method != http.MethodHead {
		_, _ = q.w.Write(out)
	}
	return nil
}
