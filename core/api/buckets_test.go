package api_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	_ "github.com/lu2000luk/kild/plugins/storage/fake" // s/fake for the bucket tests
)

type bucketView struct {
	ID, Name, S3Name, Endpoint, Region, StorageInstance string
	KeysCount                                           int
	Usage                                               *struct{ Objects, Bytes int64 }
}

type bucketKey struct {
	AccessKeyID, Permission, SecretAccessKey string
	Current                                  bool
}

// TestBuckets walks a bucket's life through the API: deploy creates it with
// a first key in the resource's variables, objects go in and out through the
// API and through the S3 gateway, keys are made, rotated and revoked.
func TestBuckets(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	var inst struct{ ID string }
	owner.ok("POST", "/v1/components", map[string]any{"component": "s/fake", "name": "Fake buckets", "isDefault": true}, &inst)
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		var v struct{ Instance struct{ State string } }
		if owner.ok("GET", "/v1/components/"+inst.ID, nil, &v); v.Instance.State == "serving" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("s/fake never ran: %+v", v)
		}
	}
	p := owner.project("files")
	env := "/v1/environments/" + p.Environment.ID

	var cs changeset
	owner.ok("POST", env+"/changeset/changes", map[string]any{"op": "create", "input": map[string]any{
		"name": "Media", "kind": "bucket", "config": map[string]any{"maxBytes": 1 << 20}}}, &cs)
	owner.ok("POST", env+"/changeset/apply", map[string]any{"deploy": false}, nil)

	var list struct{ Items []bucketView }
	owner.ok("GET", env+"/buckets", nil, &list)
	if len(list.Items) != 1 {
		t.Fatalf("buckets %+v", list.Items)
	}
	b := list.Items[0]
	if !strings.HasPrefix(b.S3Name, "media-") || b.KeysCount != 1 || b.Region == "" || b.StorageInstance == "" {
		t.Fatalf("bucket %+v", b)
	}
	base := env + "/buckets/" + b.ID

	// The first key and the endpoint are the resource's variables; the secret is sealed.
	head, err := h.st.GetRevision(context.Background(), p.Environment.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	vars := head.Document.Resources[b.ID].Variables
	if vars["BUCKET"].Value != b.S3Name || vars["ACCESS_KEY_ID"].Value == "" || !vars["SECRET_ACCESS_KEY"].Sealed || vars["SECRET_ACCESS_KEY"].Value == "secret" {
		t.Fatalf("variables %+v", vars)
	}

	// Objects through the API.
	put := func(key, body string) *http.Response {
		req, _ := http.NewRequest("PUT", h.srv.URL+base+"/objects/content?key="+url.QueryEscape(key), strings.NewReader(body))
		res, err := owner.hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		return res
	}
	if res := put("docs/hello.txt", "hello world"); res.StatusCode >= 300 {
		t.Fatalf("upload %d", res.StatusCode)
	}
	res := owner.do("GET", base+"/objects/content?key=docs/hello.txt", nil, nil, "Range: bytes=6-")
	if raw, _ := io.ReadAll(res.Body); res.StatusCode != http.StatusPartialContent || string(raw) != "world" {
		t.Fatalf("range get %d %q", res.StatusCode, raw)
	}
	if res := put("big.bin", strings.Repeat("x", 2<<20)); res.StatusCode < 400 {
		t.Fatalf("upload past maxBytes %d", res.StatusCode)
	}
	var objs struct {
		Folders []string
		Objects []struct{ Key string }
	}
	owner.ok("GET", base+"/objects", nil, &objs)
	if len(objs.Folders) != 1 || objs.Folders[0] != "docs/" || len(objs.Objects) != 0 {
		t.Fatalf("root listing %+v", objs)
	}

	// A read-only key works through the gateway for reads only.
	var ro bucketKey
	owner.ok("POST", base+"/keys", map[string]any{"name": "cdn", "permission": "read"}, &ro)
	if ro.SecretAccessKey == "" || ro.Permission != "read" {
		t.Fatalf("new key %+v", ro)
	}
	gw := httptest.NewServer(h.api.S3Handler())
	defer gw.Close()
	mc := func(k bucketKey) *minio.Client {
		c, err := minio.New(strings.TrimPrefix(gw.URL, "http://"), &minio.Options{Creds: credentials.NewStaticV4(k.AccessKeyID, k.SecretAccessKey, ""), Region: b.Region})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	ctx := context.Background()
	obj, err := mc(ro).GetObject(ctx, b.S3Name, "docs/hello.txt", minio.GetObjectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if raw, err := io.ReadAll(obj); err != nil || string(raw) != "hello world" {
		t.Fatalf("gateway get %q %v", raw, err)
	}
	if _, err := mc(ro).PutObject(ctx, b.S3Name, "nope.txt", strings.NewReader("x"), 1, minio.PutObjectOptions{}); err == nil {
		t.Fatal("read-only key wrote")
	}

	// Rotation stages new variables; the new key writes.
	var rot bucketKey
	owner.ok("POST", base+"/keys/rotate", nil, &rot)
	if rot.SecretAccessKey == "" || rot.Permission != "readwrite" {
		t.Fatalf("rotated %+v", rot)
	}
	if _, err := mc(rot).PutObject(ctx, b.S3Name, "up.txt", bytes.NewReader([]byte("abc")), 3, minio.PutObjectOptions{}); err != nil {
		t.Fatal(err)
	}

	// Presigned GET, re-pointed at the test gateway.
	var pre struct{ URL string }
	owner.ok("POST", base+"/presign", map[string]any{"key": "up.txt", "method": "GET", "expiresSeconds": 60}, &pre)
	u, err := url.Parse(pre.URL)
	if err != nil {
		t.Fatal(err)
	}
	gu, _ := url.Parse(gw.URL)
	u.Scheme, u.Host = gu.Scheme, gu.Host
	// The signature covers the host, so send the signed one.
	signedHost, _ := url.Parse(pre.URL)
	req, _ := http.NewRequest("GET", u.String(), nil)
	req.Host = signedHost.Host
	pres, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(pres.Body)
	_ = pres.Body.Close()
	if pres.StatusCode != 200 || string(raw) != "abc" {
		t.Fatalf("presigned get %d %s", pres.StatusCode, raw)
	}

	// Revoking a key locks it out at once.
	owner.ok("DELETE", base+"/keys/"+ro.AccessKeyID, nil, nil)
	if _, err := mc(ro).StatObject(ctx, b.S3Name, "up.txt", minio.StatObjectOptions{}); err == nil {
		t.Fatal("revoked key still reads")
	}
	var keys struct{ Items []bucketKey }
	owner.ok("GET", base+"/keys", nil, &keys)
	if len(keys.Items) != 2 {
		t.Fatalf("keys after revoke %+v", keys.Items)
	}

	// Public access and CORS (D164): validated when staged, served once applied.
	owner.fails(422, "invalid", "PUT", base+"/access", map[string]any{"cors": []any{map[string]any{"allowedOrigins": []string{"https://a.com/path"}, "allowedMethods": []string{"GET"}}}})
	owner.fails(422, "invalid", "PUT", base+"/access", map[string]any{})
	owner.fails(404, "no_bucket", "PUT", env+"/buckets/res_nope/access", map[string]any{"publicRead": true})
	owner.ok("PUT", base+"/access", map[string]any{"publicRead": true, "publicPrefixes": []string{"docs/"},
		"cors": []any{map[string]any{"allowedOrigins": []string{"https://*.example.com"}, "allowedMethods": []string{"GET"}}}}, nil)
	owner.ok("POST", env+"/changeset/apply", map[string]any{"deploy": false}, nil)
	var pub struct {
		Public         bool
		PublicPrefixes []string
		PublicURLs     []string                            `json:"publicUrls"`
		CORS           []struct{ AllowedOrigins []string } `json:"cors"`
	}
	owner.ok("GET", env+"/buckets", nil, nil) // the list reconciles records with the new head at once
	owner.ok("GET", base, nil, &pub)
	if !pub.Public || len(pub.PublicPrefixes) != 1 || len(pub.PublicURLs) != 1 || !strings.HasSuffix(pub.PublicURLs[0], "/"+b.S3Name+"/") || len(pub.CORS) != 1 {
		t.Fatalf("public bucket view %+v", pub)
	}
	anon := func(method, path string, hdr ...string) *http.Response {
		req, _ := http.NewRequest(method, gw.URL+"/"+b.S3Name+path, nil)
		for i := 0; i+1 < len(hdr); i += 2 {
			req.Header.Set(hdr[i], hdr[i+1])
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		return res
	}
	if r := anon("GET", "/docs/hello.txt"); r.StatusCode != 200 {
		t.Fatalf("anonymous read in a public folder: %d", r.StatusCode)
	}
	if r := anon("GET", "/up.txt"); r.StatusCode != 403 {
		t.Fatalf("anonymous read outside the public folders: %d", r.StatusCode)
	}
	if r := anon("OPTIONS", "/docs/hello.txt", "Origin", "https://app.example.com", "Access-Control-Request-Method", "GET"); r.StatusCode != 200 || r.Header.Get("Access-Control-Allow-Origin") != "https://app.example.com" {
		t.Fatalf("preflight from an allowed origin: %d %v", r.StatusCode, r.Header)
	}
	if r := anon("OPTIONS", "/docs/hello.txt", "Origin", "https://app.example.com", "Access-Control-Request-Method", "PUT"); r.StatusCode != 403 {
		t.Fatalf("preflight for a method no rule allows: %d", r.StatusCode)
	}

	// Emptying needs the bucket's name typed.
	owner.fails(422, "confirmation_required", "POST", base+"/empty", map[string]any{"confirm": "nope"})
	var emptied struct{ Deleted int }
	owner.ok("POST", base+"/empty", map[string]any{"confirm": b.S3Name}, &emptied)
	if emptied.Deleted != 2 {
		t.Fatalf("emptied %+v", emptied)
	}
}
