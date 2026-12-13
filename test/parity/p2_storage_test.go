package parity

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// Storage area (OXU-641): buckets through Kild's S3 gateway, the s/local,
// s/s3 and s/r2 backends, volume snapshots.

type bucketView struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	S3Name          string `json:"s3Name"`
	Endpoint        string `json:"endpoint"`
	Region          string `json:"region"`
	StorageInstance string `json:"storageInstance"`
}

type bucketKey struct {
	ID          string `json:"id"`
	AccessKeyID string `json:"accessKeyId"`
	Secret      string `json:"secretAccessKey"`
	Permission  string `json:"permission"`
}

// waitBucket waits until bucket resource id is provisioned in p.
func (p project) waitBucket(t *testing.T, id string) bucketView {
	t.Helper()
	var b bucketView
	eventually(t, func() string { return "bucket " + id + " was never provisioned (GET /v1/environments/{env}/buckets)" }, func() bool {
		var out struct{ Items []bucketView }
		p.c.ok(t, "GET", "/v1/environments/"+p.Env+"/buckets", nil, &out)
		for _, x := range out.Items {
			if x.ID == id {
				b = x
				return true
			}
		}
		return false
	})
	return b
}

func (p project) bucketKey(t *testing.T, id, permission string) bucketKey {
	t.Helper()
	var k bucketKey
	p.c.ok(t, "POST", "/v1/environments/"+p.Env+"/buckets/"+id+"/keys", map[string]string{"name": "parity-" + permission, "permission": permission}, &k)
	if k.AccessKeyID == "" || k.Secret == "" {
		t.Fatalf("creating a %s key returned no credentials: %+v", permission, k)
	}
	return k
}

// s3For is an S3 client on the bucket's gateway endpoint with key k.
func s3For(t *testing.T, b bucketView, k bucketKey) *minio.Client {
	t.Helper()
	u, err := url.Parse(b.Endpoint)
	if err != nil || u.Host == "" {
		t.Fatalf("bucket endpoint %q is not a URL", b.Endpoint)
	}
	res, err := http.Get(b.Endpoint + "/")
	if err != nil {
		t.Fatalf("the S3 gateway at %s does not answer (%v): another program may hold its port; run with KILD_S3_GATEWAY_LISTEN=127.0.0.1:<free port>", b.Endpoint, err)
	}
	_ = res.Body.Close()
	mc, err := minio.New(u.Host, &minio.Options{Creds: credentials.NewStaticV4(k.AccessKeyID, k.Secret, ""), Secure: u.Scheme == "https",
		Region: b.Region, BucketLookup: minio.BucketLookupPath})
	if err != nil {
		t.Fatal(err)
	}
	return mc
}

func s3Put(ctx context.Context, mc *minio.Client, bucket, key, body string) error {
	_, err := mc.PutObject(ctx, bucket, key, strings.NewReader(body), int64(len(body)), minio.PutObjectOptions{ContentType: "text/plain"})
	return err
}

func s3Get(ctx context.Context, mc *minio.Client, bucket, key string) (string, error) {
	o, err := mc.GetObject(ctx, bucket, key, minio.GetObjectOptions{})
	if err != nil {
		return "", err
	}
	defer func() { _ = o.Close() }()
	b, err := io.ReadAll(o)
	return string(b), err
}

type objectList struct {
	Objects []struct {
		Key  string `json:"key"`
		Size int64  `json:"size"`
	} `json:"objects"`
	Folders []string `json:"folders"`
}

func (p project) objects(t *testing.T, id, prefix string) objectList {
	t.Helper()
	var out objectList
	p.c.ok(t, "GET", "/v1/environments/"+p.Env+"/buckets/"+id+"/objects?prefix="+url.QueryEscape(prefix), nil, &out)
	return out
}

func TestStorageBuckets(t *testing.T) {
	c := item(t, "storage.buckets")
	ctx := context.Background()
	p := newProject(t, c)
	id := p.create(t, map[string]any{"name": "assets", "kind": "bucket"})
	p.apply(t, true, "parity: bucket")
	b := p.waitBucket(t, id)
	if b.S3Name == "" || b.Endpoint == "" {
		t.Fatalf("bucket view %+v lacks its S3 name or endpoint", b)
	}
	vars, _ := p.resolved(t, id)
	if vars["BUCKET"].Value != b.S3Name || vars["AWS_ENDPOINT_URL_S3"].Value != b.Endpoint || vars["AWS_ACCESS_KEY_ID"].Value == "" || !vars["AWS_SECRET_ACCESS_KEY"].Secret {
		t.Errorf("a bucket exports BUCKET=%q AWS_ENDPOINT_URL_S3=%q AWS_ACCESS_KEY_ID=%q (secret key marked secret: %v)",
			vars["BUCKET"].Value, vars["AWS_ENDPOINT_URL_S3"].Value, vars["AWS_ACCESS_KEY_ID"].Value, vars["AWS_SECRET_ACCESS_KEY"].Secret)
	}

	rw := p.bucketKey(t, id, "readwrite")
	mc := s3For(t, b, rw)
	if err := s3Put(ctx, mc, b.S3Name, "docs/hello.txt", "hello parity"); err != nil {
		t.Fatalf("PutObject through the gateway: %v", err)
	}
	if got, err := s3Get(ctx, mc, b.S3Name, "docs/hello.txt"); err != nil || got != "hello parity" {
		t.Fatalf("GetObject through the gateway: %q, %v", got, err)
	}
	var keys []string
	for o := range mc.ListObjects(ctx, b.S3Name, minio.ListObjectsOptions{Recursive: true}) {
		if o.Err != nil {
			t.Fatalf("ListObjects: %v", o.Err)
		}
		keys = append(keys, o.Key)
	}
	if strings.Join(keys, ",") != "docs/hello.txt" {
		t.Errorf("ListObjects lists %v", keys)
	}

	// The dashboard's browser sees the same objects.
	if l := p.objects(t, id, "docs/"); len(l.Objects) != 1 || l.Objects[0].Key != "docs/hello.txt" || l.Objects[0].Size != int64(len("hello parity")) {
		t.Errorf("the object browser lists %+v under docs/", l)
	}

	// A presigned URL works without credentials.
	var pre struct{ URL string }
	c.ok(t, "POST", "/v1/environments/"+p.Env+"/buckets/"+id+"/presign", map[string]any{"key": "docs/hello.txt", "method": "GET"}, &pre)
	res, err := http.Get(pre.URL)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if res.StatusCode != 200 || string(got) != "hello parity" {
		t.Errorf("GET of a presigned URL: %d %q", res.StatusCode, got)
	}

	// A read-only key reads but cannot write.
	ro := s3For(t, b, p.bucketKey(t, id, "read"))
	if _, err := s3Get(ctx, ro, b.S3Name, "docs/hello.txt"); err != nil {
		t.Errorf("a read key cannot read: %v", err)
	}
	if err := s3Put(ctx, ro, b.S3Name, "nope.txt", "x"); err == nil || minio.ToErrorResponse(err).Code != "AccessDenied" {
		t.Errorf("a read key wrote an object (err %v), want AccessDenied", err)
	}

	// A revoked key stops working.
	c.ok(t, "DELETE", "/v1/environments/"+p.Env+"/buckets/"+id+"/keys/"+rw.ID, nil, nil)
	eventually(t, func() string { return "a revoked key still reads the bucket" }, func() bool {
		_, err := s3Get(ctx, mc, b.S3Name, "docs/hello.txt")
		return err != nil
	})

	// Deleting through the API empties it for S3 clients too.
	c.ok(t, "POST", "/v1/environments/"+p.Env+"/buckets/"+id+"/objects/delete", map[string]any{"keys": []string{"docs/hello.txt"}}, nil)
	if _, err := s3Get(ctx, ro, b.S3Name, "docs/hello.txt"); minio.ToErrorResponse(err).Code != "NoSuchKey" {
		t.Errorf("after deleting through the API, GetObject answers %v, want NoSuchKey", err)
	}
}

// newComponent creates a component instance, removed when the test ends.
func newComponent(t *testing.T, c *client, component, name string, config map[string]any) string {
	t.Helper()
	var out struct{ ID, State string }
	c.ok(t, "POST", "/v1/components", map[string]any{"component": component, "name": name, "config": config}, &out)
	t.Cleanup(func() { _ = c.call("DELETE", "/v1/components/"+out.ID, nil, nil) })
	eventually(t, func() string { return component + " instance " + out.ID + " never started serving; last: " + out.State }, func() bool {
		var v struct {
			Instance struct{ State, LastError string }
		}
		c.ok(t, "GET", "/v1/components/"+out.ID, nil, &v)
		out.State = v.Instance.State + " " + v.Instance.LastError
		return v.Instance.State == "serving"
	})
	return out.ID
}

// putResources adds resources (id → document entry) to p's head document in one revision.
func (p project) putResources(t *testing.T, add map[string]map[string]any) {
	t.Helper()
	code, hdr, body, err := p.c.raw("GET", p.envPath()+"/document", nil)
	if err != nil || code != 200 {
		t.Fatalf("GET document: %d %v %s", code, err, body)
	}
	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err != nil {
		t.Fatal(err)
	}
	doc := raw["document"].(map[string]any)
	res, _ := doc["resources"].(map[string]any)
	if res == nil {
		res = map[string]any{}
		doc["resources"] = res
	}
	for id, r := range add {
		res[id] = r
	}
	p.c.ok(t, "PUT", p.envPath()+"/document", map[string]any{"document": doc, "message": "parity: bound buckets"}, nil, "If-Match: "+hdr.Get("ETag"))
}

func TestStorageBucketBackends(t *testing.T) {
	c := item(t, "storage.bucket-backends")
	ctx := context.Background()
	p := newProject(t, c)

	// The "provider": a bucket on the default storage, reached through the gateway like any S3.
	prov := p.create(t, map[string]any{"name": "provider", "kind": "bucket"})
	p.apply(t, true, "parity: provider bucket")
	pb := p.waitBucket(t, prov)
	pk := p.bucketKey(t, prov, "readwrite")

	local := newComponent(t, c, "s/local", fmt.Sprintf("parity-local-%d", seq.Add(1)), map[string]any{"minFreeGiB": 0})
	s3 := newComponent(t, c, "s/s3", fmt.Sprintf("parity-s3-%d", seq.Add(1)), map[string]any{"endpoint": pb.Endpoint, "region": pb.Region,
		"accessKeyId": pk.AccessKeyID, "secretAccessKey": pk.Secret, "pathStyle": "on", "sharedBucket": pb.S3Name})
	r2 := newComponent(t, c, "s/r2", fmt.Sprintf("parity-r2-%d", seq.Add(1)), map[string]any{"accountId": strings.Repeat("0a", 16), "endpointOverride": pb.Endpoint,
		"accessKeyId": pk.AccessKeyID, "secretAccessKey": pk.Secret, "sharedBucket": pb.S3Name})

	backends := map[string]string{"on-local": local, "on-s3": s3, "on-r2": r2}
	ids := map[string]string{}
	bound := map[string]map[string]any{}
	for name, inst := range backends {
		ids[name] = fmt.Sprintf("res_01parity%015d", seq.Add(1))
		bound[ids[name]] = map[string]any{"kind": "bucket", "name": name, "bindings": map[string]string{"storage": inst}}
	}
	p.putResources(t, bound)

	for name, inst := range backends {
		t.Run(name, func(t *testing.T) {
			b := p.waitBucket(t, ids[name])
			if b.StorageInstance != inst {
				t.Fatalf("bucket %s is stored on %s, want the bound instance %s", name, b.StorageInstance, inst)
			}
			mc := s3For(t, b, p.bucketKey(t, ids[name], "readwrite"))
			body := "kept on " + name
			if err := s3Put(ctx, mc, b.S3Name, "obj.txt", body); err != nil {
				t.Fatalf("PutObject into %s: %v", name, err)
			}
			if got, err := s3Get(ctx, mc, b.S3Name, "obj.txt"); err != nil || got != body {
				t.Fatalf("GetObject from %s: %q, %v", name, got, err)
			}
			if inst == local {
				return
			}
			// s/s3 and s/r2 keep the data in the provider's shared bucket.
			found := false
			pc := s3For(t, pb, pk)
			for o := range pc.ListObjects(ctx, pb.S3Name, minio.ListObjectsOptions{Recursive: true}) {
				if o.Err == nil && strings.HasSuffix(o.Key, "obj.txt") {
					if got, _ := s3Get(ctx, pc, pb.S3Name, o.Key); got == body {
						found = true
					}
				}
			}
			if !found {
				t.Errorf("the object written to %s is not in the provider bucket %s", name, pb.S3Name)
			}
		})
	}
}

type snapshotView struct {
	ID, VolumeID, Name, Reason string
	CreatedAt                  time.Time
}

func TestStorageVolumeSnapshots(t *testing.T) {
	c := item(t, "storage.volume-snapshots")
	p := newProject(t, c)
	vol := p.create(t, map[string]any{"name": "uploads", "kind": "volume", "config": map[string]any{"sizeBytes": 1 << 30}})
	web := p.service(t, "web", nil, nil)
	p.update(t, web, map[string]any{"volumes": []map[string]string{{"volume": vol, "mountPath": "/data"}}})
	p.deployOne(t, web)
	base := p.envPath()[len("/v1/environments/"):]
	vp := "/v1/environments/" + base + "/volumes/" + vol + "/snapshots"

	var capab struct {
		Supported   bool
		Driver, Fix string
	}
	c.ok(t, "GET", vp+"/capability", nil, &capab)
	if !capab.Supported {
		t.Fatalf("the volume driver %s cannot snapshot (fix: %s)", capab.Driver, capab.Fix)
	}
	var snap snapshotView
	c.ok(t, "POST", vp, map[string]any{"name": "before-migration"}, &snap)
	if snap.ID == "" || snap.Name != "before-migration" || snap.VolumeID != vol || snap.Reason != "manual" {
		t.Fatalf("taking a snapshot answered %+v", snap)
	}
	var list struct{ Items []snapshotView }
	c.ok(t, "GET", vp, nil, &list)
	if len(list.Items) != 1 || list.Items[0].ID != snap.ID {
		t.Fatalf("the snapshot list is %+v", list.Items)
	}

	// Restore (replace): a new volume, staged, attached where the old one was.
	var rest struct {
		VolumeID  string
		Changeset changeset
	}
	c.ok(t, "POST", vp+"/"+snap.ID+"/restore", map[string]any{"mode": "replace"}, &rest)
	if rest.VolumeID == "" || rest.VolumeID == vol {
		t.Fatalf("restoring staged volume %q", rest.VolumeID)
	}
	if v := p.view(t); v.Changeset == nil || !strings.Contains(toJSON(v.Changeset.Changes), rest.VolumeID) {
		t.Fatal("the restore is not staged in the draft")
	}
	p.deployOne(t, web)
	if r := p.view(t).res(t, web); len(r.Volumes) != 1 || r.Volumes[0].ID != rest.VolumeID || r.Volumes[0].MountPath != "/data" {
		t.Errorf("after deploying the restore web mounts %+v, want %s at /data", r.Volumes, rest.VolumeID)
	}

	// Clone: another, unattached volume.
	var clone struct{ VolumeID string }
	c.ok(t, "POST", vp+"/"+snap.ID+"/clone", map[string]any{"name": "uploads-copy"}, &clone)
	if clone.VolumeID == "" {
		t.Error("cloning staged no volume")
	}
	p.apply(t, false, "parity: clone")

	c.ok(t, "DELETE", vp+"/"+snap.ID+"?confirm=true", nil, nil)
	c.ok(t, "GET", vp, nil, &list)
	if len(list.Items) != 0 {
		t.Errorf("%d snapshots left after deleting the only one", len(list.Items))
	}
}
