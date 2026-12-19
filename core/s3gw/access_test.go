package s3gw

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

func intp(n int) *int { return &n }

func TestMatchCORS(t *testing.T) {
	rules := []CORSRule{
		{ID: "app", AllowedOrigins: []string{"https://*.example.com"}, AllowedMethods: []string{"GET", "PUT"}, AllowedHeaders: []string{"content-type", "x-amz-*"}},
		{ID: "any", AllowedOrigins: []string{"*"}, AllowedMethods: []string{"GET"}},
	}
	for _, c := range []struct {
		origin, method string
		headers        []string
		want           string
	}{
		{"https://app.example.com", "PUT", []string{"Content-Type", "x-amz-date"}, "app"},
		{"HTTPS://APP.EXAMPLE.COM", "put", nil, "app"},
		{"https://app.example.com", "PUT", []string{"authorization"}, ""}, // a header no rule allows
		{"https://app.example.com", "GET", []string{"authorization"}, ""},
		{"https://app.example.com", "GET", nil, "app"},     // first match wins
		{"https://example.com", "GET", nil, "any"},         // *.example.com needs a subdomain
		{"https://evil.com", "PUT", nil, ""},               // any-origin rule is GET only
		{"http://app.example.com", "PUT", nil, ""},         // scheme is part of the origin
		{"https://a.example.com.evil.com", "PUT", nil, ""}, // suffix must match
		{"https://app.example.com", "DELETE", nil, ""},
	} {
		got := ""
		if r := MatchCORS(rules, c.origin, c.method, c.headers); r != nil {
			got = r.ID
		}
		if got != c.want {
			t.Errorf("MatchCORS(%s %s %v) = %q, want %q", c.origin, c.method, c.headers, got, c.want)
		}
	}
	if MatchCORS(nil, "https://x.com", "GET", nil) != nil {
		t.Fatal("no rules matched")
	}
}

func TestValidateCORSAndPrefixes(t *testing.T) {
	ok := CORSRule{AllowedOrigins: []string{"https://app.example.com", "https://*.example.com", "*", "http://localhost:5173"}, AllowedMethods: []string{"GET", "HEAD"},
		AllowedHeaders: []string{"*"}, ExposeHeaders: []string{"ETag"}, MaxAgeSeconds: intp(0)}
	if err := ValidateCORS([]CORSRule{ok}, 100); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		rule CORSRule
		want string
	}{
		{CORSRule{AllowedMethods: []string{"GET"}}, "no allowed origin"},
		{CORSRule{AllowedOrigins: []string{"*"}}, "no allowed method"},
		{CORSRule{AllowedOrigins: []string{"*"}, AllowedMethods: []string{"get"}}, "uppercase"},
		{CORSRule{AllowedOrigins: []string{"*"}, AllowedMethods: []string{"PATCH"}}, "not one of"},
		{CORSRule{AllowedOrigins: []string{"https://a.com/path"}, AllowedMethods: []string{"GET"}}, "has a path"},
		{CORSRule{AllowedOrigins: []string{"a.com"}, AllowedMethods: []string{"GET"}}, "scheme://host"},
		{CORSRule{AllowedOrigins: []string{"https://*.*.com"}, AllowedMethods: []string{"GET"}}, "more than one"},
		{CORSRule{AllowedOrigins: []string{"*"}, AllowedMethods: []string{"GET"}, AllowedHeaders: []string{"x-*-*"}}, "at most one"},
		{CORSRule{AllowedOrigins: []string{"*"}, AllowedMethods: []string{"GET"}, ExposeHeaders: []string{"x-amz-*"}}, "without *"},
		{CORSRule{AllowedOrigins: []string{"*"}, AllowedMethods: []string{"GET"}, MaxAgeSeconds: intp(-1)}, "negative"},
		{CORSRule{ID: strings.Repeat("x", 256), AllowedOrigins: []string{"*"}, AllowedMethods: []string{"GET"}}, "255"},
	} {
		err := ValidateCORS([]CORSRule{ok, c.rule}, 100)
		if err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), "cors rule 2") {
			t.Errorf("ValidateCORS(%+v) = %v, want %q", c.rule, err, c.want)
		}
	}
	if err := ValidateCORS([]CORSRule{ok, ok}, 1); err == nil || !strings.Contains(err.Error(), "s3.gateway.cors.max_rules") {
		t.Errorf("limit: %v", err)
	}
	if err := ValidatePrefixes([]string{"assets/", "img"}, 10); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		pp   []string
		want string
	}{{[]string{""}, "whole bucket"}, {[]string{"/assets/"}, "leading slash"}, {[]string{"a", "b"}, "max_prefixes"}, {[]string{strings.Repeat("k", 1025)}, "1024"}} {
		if err := ValidatePrefixes(c.pp, 1); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("ValidatePrefixes(%v) = %v, want %q", c.pp, err, c.want)
		}
	}
}

func TestAnonymousDenied(t *testing.T) {
	private := &Bucket{Name: "p"}
	whole := &Bucket{Name: "w", PublicRead: true}
	listed := &Bucket{Name: "l", PublicRead: true, PublicList: true, PublicPrefixes: []string{"assets/", "img/"}}
	for _, c := range []struct {
		b               *Bucket
		op, key, prefix string
		allowed         bool
		why             string
	}{
		{private, "GetObject", "a", "", false, "not public"},
		{private, "HeadBucket", "", "", false, "not public"},
		{whole, "GetObject", "any/key", "", true, ""},
		{whole, "HeadObject", "k", "", true, ""},
		{whole, "HeadBucket", "", "", true, ""},
		{whole, "GetBucketLocation", "", "", true, ""},
		{whole, "ListObjectsV2", "", "", false, "listing is off"},
		{whole, "PutObject", "k", "", false, "reads only"},
		{whole, "DeleteObject", "k", "", false, "reads only"},
		{whole, "GetBucketCors", "", "", false, "reads only"},
		{whole, "ListMultipartUploads", "", "", false, "reads only"},
		{listed, "GetObject", "assets/app.js", "", true, ""},
		{listed, "GetObject", "secret.txt", "", false, "only keys under assets/, img/"},
		{listed, "GetObject", "assetsX/app.js", "", false, "only keys under"},
		{listed, "ListObjects", "", "img/", true, ""},
		{listed, "ListObjectsV2", "", "img/2024/", true, ""},
		{listed, "ListObjectsV2", "", "", false, "outside them"},
		{listed, "ListObjectsV2", "", "im", false, "outside them"},
	} {
		why, fix := c.b.AnonymousDenied(c.op, c.key, c.prefix)
		if (why == "") != c.allowed || !strings.Contains(why, c.why) || why != "" && fix == "" {
			t.Errorf("%s %s %q prefix %q: why %q fix %q, want allowed=%v why~%q", c.b.Name, c.op, c.key, c.prefix, why, fix, c.allowed, c.why)
		}
	}
}

func TestPublicAccessGateway(t *testing.T) {
	e := newEnv(t)
	pub := e.bucket("public")
	pub.PublicPrefixes = []string{"assets/"}
	for k, v := range map[string]string{"assets/a.txt": "aa", "secret.txt": "ss"} {
		e.store.buckets["kild-public"][k] = &memObject{info: infoFrom(k, nil, []byte(v), md5hex([]byte(v)), 0), data: []byte(v)}
	}
	get := func(method, path string) (int, string) {
		status, body, _ := do(t, mustReq(t, method, e.srv.URL+path, nil))
		return status, body
	}
	if s, b := get("GET", "/public/assets/a.txt"); s != 200 || b != "aa" {
		t.Fatalf("public prefix GET: %d %s", s, b)
	}
	if s, _ := get("HEAD", "/public/assets/a.txt"); s != 200 {
		t.Fatalf("public prefix HEAD: %d", s)
	}
	s, b := get("GET", "/public/secret.txt")
	wantCode(t, s, b, 403, "AccessDenied")
	if !strings.Contains(b, "assets/") || !strings.Contains(b, "Access tab") {
		t.Fatalf("prefix denial should say why and how to fix: %s", b)
	}
	s, b = get("GET", "/public?list-type=2&prefix=assets/")
	wantCode(t, s, b, 403, "AccessDenied")
	pub.PublicList = true
	if s, b = get("GET", "/public?list-type=2&prefix=assets/"); s != 200 || !strings.Contains(b, "assets/a.txt") || strings.Contains(b, "secret") {
		t.Fatalf("public list under prefix: %d %s", s, b)
	}
	s, b = get("GET", "/public?list-type=2")
	wantCode(t, s, b, 403, "AccessDenied")
	for _, m := range []string{"PUT", "DELETE", "POST"} {
		s, b = get(m, "/public/assets/a.txt")
		if s != 403 && s != 501 {
			t.Fatalf("anonymous %s: %d %s", m, s, b)
		}
	}
	e.set("s3.gateway.public.allowed", false)
	s, b = get("GET", "/public/assets/a.txt")
	wantCode(t, s, b, 403, "AccessDenied")
	if !strings.Contains(b, "s3.gateway.public.allowed") {
		t.Fatalf("instance switch denial: %s", b)
	}
	// Signed requests are unaffected by the public switches.
	r := mustReq(t, "GET", e.srv.URL+"/photos?list-type=2", nil)
	sign(r, rwID, rwSecret, "kild", emptySHA256, time.Now())
	if s, b, _ := do(t, r); s != 200 {
		t.Fatalf("signed list: %d %s", s, b)
	}
}

func TestBucketCORSGateway(t *testing.T) {
	e := newEnv(t)
	e.set("s3.gateway.cors.origins", "https://global.example.org") // a bucket's own rules replace the setting
	e.bucket("photos").CORS = []CORSRule{
		{AllowedOrigins: []string{"https://*.example.com"}, AllowedMethods: []string{"GET", "PUT"}, AllowedHeaders: []string{"content-type", "x-amz-*", "authorization"}, ExposeHeaders: []string{"ETag"}, MaxAgeSeconds: intp(600)},
		{AllowedOrigins: []string{"*"}, AllowedMethods: []string{"GET", "HEAD"}},
	}
	preflight := func(origin, method, headers string) (int, string, http.Header) {
		r := mustReq(t, "OPTIONS", e.srv.URL+"/photos/k", nil)
		r.Header.Set("Origin", origin)
		r.Header.Set("Access-Control-Request-Method", method)
		if headers != "" {
			r.Header.Set("Access-Control-Request-Headers", headers)
		}
		return do(t, r)
	}
	s, b, h := preflight("https://app.example.com", "PUT", "content-type, x-amz-date")
	if s != 200 || h.Get("Access-Control-Allow-Origin") != "https://app.example.com" || h.Get("Access-Control-Allow-Credentials") != "true" ||
		h.Get("Access-Control-Allow-Methods") != "GET, PUT" || h.Get("Access-Control-Allow-Headers") != "content-type, x-amz-date" ||
		h.Get("Access-Control-Max-Age") != "600" || h.Get("Access-Control-Expose-Headers") != "ETag" {
		t.Fatalf("allowed preflight: %d %s %v", s, b, h)
	}
	s, b, h = preflight("https://anyone.org", "GET", "")
	if s != 200 || h.Get("Access-Control-Allow-Origin") != "*" || h.Get("Access-Control-Allow-Credentials") != "" || h.Get("Access-Control-Max-Age") != "3600" {
		t.Fatalf("any-origin preflight: %d %s %v", s, b, h)
	}
	for _, c := range [][3]string{{"https://anyone.org", "PUT", ""}, {"https://app.example.com", "DELETE", ""}, {"https://app.example.com", "PUT", "x-custom"}, {"https://global.example.org", "PUT", ""}} {
		s, b, h = preflight(c[0], c[1], c[2])
		wantCode(t, s, b, 403, "AccessForbidden")
		if h.Get("Access-Control-Allow-Origin") != "" || !strings.Contains(b, "Access tab") {
			t.Fatalf("refused preflight %v: %v %s", c, h, b)
		}
	}
	// Actual requests: headers only when a rule matches the origin and method.
	r := mustReq(t, "GET", e.srv.URL+"/photos?location", nil)
	r.Header.Set("Origin", "https://app.example.com")
	sign(r, rwID, rwSecret, "kild", emptySHA256, time.Now())
	if _, _, h := do(t, r); h.Get("Access-Control-Allow-Origin") != "https://app.example.com" || h.Get("Access-Control-Expose-Headers") != "ETag" {
		t.Fatalf("actual request headers: %v", h)
	}
	r = mustReq(t, "PUT", e.srv.URL+"/photos/x", []byte("x"))
	r.Header.Set("Origin", "https://anyone.org")
	if _, _, h := do(t, r); h.Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("unmatched actual request got CORS headers: %v", h)
	}
	// A bucket without rules still follows the setting.
	s, b, h = func() (int, string, http.Header) {
		r := mustReq(t, "OPTIONS", e.srv.URL+"/other/k", nil)
		r.Header.Set("Origin", "https://global.example.org")
		r.Header.Set("Access-Control-Request-Method", "DELETE")
		return do(t, r)
	}()
	if s != 200 || h.Get("Access-Control-Allow-Origin") != "https://global.example.org" {
		t.Fatalf("setting fallback: %d %s %v", s, b, h)
	}
}

func TestBucketAccessSubresources(t *testing.T) {
	e := newEnv(t)
	signed := func(method, path string) (int, string, http.Header) {
		r := mustReq(t, method, e.srv.URL+path, nil)
		sign(r, rwID, rwSecret, "kild", emptySHA256, time.Now())
		return do(t, r)
	}
	s, b, _ := signed("GET", "/photos?cors")
	wantCode(t, s, b, 404, "NoSuchCORSConfiguration")
	e.bucket("photos").CORS = []CORSRule{{ID: "r1", AllowedOrigins: []string{"*"}, AllowedMethods: []string{"GET"}, MaxAgeSeconds: intp(60)}}
	if s, b, _ = signed("GET", "/photos?cors"); s != 200 || !strings.Contains(b, "<CORSConfiguration") || !strings.Contains(b, "<CORSRule><ID>r1</ID><AllowedOrigin>*</AllowedOrigin><AllowedMethod>GET</AllowedMethod><MaxAgeSeconds>60</MaxAgeSeconds></CORSRule>") {
		t.Fatalf("GetBucketCors: %d %s", s, b)
	}
	for _, m := range []string{"PUT", "DELETE"} {
		s, b, _ = signed(m, "/photos?cors")
		wantCode(t, s, b, 501, "NotImplemented")
		if !strings.Contains(b, "Access tab") || !strings.Contains(b, "/access") {
			t.Fatalf("%s cors should point at the Access tab and the API: %s", m, b)
		}
	}
	s, b, _ = signed("GET", "/photos?policy")
	wantCode(t, s, b, 404, "NoSuchBucketPolicy")
	if s, b, _ = signed("GET", "/photos?policyStatus"); s != 200 || !strings.Contains(b, "<IsPublic>false</IsPublic>") {
		t.Fatalf("policy status private: %d %s", s, b)
	}
	ph := e.bucket("photos")
	ph.PublicRead, ph.PublicList, ph.PublicPrefixes = true, true, []string{"assets/"}
	if s, b, _ = signed("GET", "/photos?policy"); s != 200 || !strings.Contains(b, `"arn:aws:s3:::photos/assets/*"`) || !strings.Contains(b, `"s3:prefix":["assets/*"]`) || !strings.Contains(b, "s3:ListBucket") {
		t.Fatalf("GetBucketPolicy: %d %s", s, b)
	}
	if s, b, _ = signed("GET", "/photos?policyStatus"); s != 200 || !strings.Contains(b, "<IsPublic>true</IsPublic>") {
		t.Fatalf("policy status public: %d %s", s, b)
	}
	// Anonymous callers can't read the configuration, even on a public bucket.
	s, b, _ = do(t, mustReq(t, "GET", e.srv.URL+"/photos?cors", nil))
	wantCode(t, s, b, 403, "AccessDenied")
	e.set("s3.gateway.public.allowed", false)
	if s, b, _ = signed("GET", "/photos?policyStatus"); !strings.Contains(b, "<IsPublic>false</IsPublic>") {
		t.Fatalf("policy status with public buckets off: %d %s", s, b)
	}
}
