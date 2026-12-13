package s3

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"time"

	"github.com/minio/minio-go/v7"

	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
)

// test backs "Test connection": reach the endpoint, then write, read and
// delete one object, each step saying what failed, why, and how to fix it.
func (d *driver) test(ctx context.Context, raw json.RawMessage) *componentv1.TestConfigResponse {
	res := &componentv1.TestConfigResponse{}
	step := func(name string, start time.Time, err error, okMsg string) bool {
		s := &componentv1.TestStep{Name: name, Ok: err == nil, DurationMs: time.Since(start).Milliseconds(), Message: okMsg}
		if err != nil {
			s.Message = err.Error()
			res.Message = s.Message
		}
		res.Steps = append(res.Steps, s)
		return err == nil
	}
	start := time.Now()
	cfg, err := d.decode(raw)
	var c *conn
	if err == nil {
		c, err = d.connect(cfg)
	}
	if !step("Read the config", start, err, "") {
		return res
	}
	ctx, cancel := context.WithTimeout(ctx, 3*secs(cfg.RequestTimeoutSeconds))
	defer cancel()

	bkt, key, temp := cfg.SharedBucket, ".kild/test-"+randHex(), false
	if bkt == "" {
		bkt = cfg.TestBucket
	}
	if bkt == "" { // bucketPrefix mode without a test bucket: make a temporary one
		bkt, key, temp = cfg.BucketPrefix+"test-"+randHex(), "kild-test", true
	}

	start = time.Now()
	if temp {
		err = c.core.MakeBucket(ctx, bkt, minio.MakeBucketOptions{Region: cfg.Region})
		if err != nil {
			err = fmt.Errorf("could not create the temporary test bucket %s: %s. Set testBucket to an existing bucket the key can write, or allow the key to create buckets (bucketPrefix mode needs that)", bkt, d.explainWith(cfg, err))
		}
		defer func() { _ = c.core.RemoveBucket(context.WithoutCancel(ctx), bkt) }()
		if !step("Reach "+cfg.Endpoint+" and create a bucket", start, err, "created "+bkt) {
			return res
		}
	} else {
		var ok bool
		ok, err = c.core.BucketExists(ctx, bkt)
		if err == nil && !ok {
			err = fmt.Errorf("the bucket %s does not exist on %s: create it in the provider's console, or fix the bucket name in the config", bkt, cfg.Endpoint)
		} else if err != nil {
			err = fmt.Errorf("%s", d.explainWith(cfg, err))
		}
		if !step("Reach "+cfg.Endpoint+" and find bucket "+bkt, start, err, "") {
			return res
		}
	}

	start = time.Now()
	data := []byte("kild connection test " + time.Now().UTC().Format(time.RFC3339))
	_, err = c.core.PutObject(ctx, bkt, key, bytes.NewReader(data), int64(len(data)), "", "", minio.PutObjectOptions{ContentType: "text/plain"})
	if err != nil {
		err = fmt.Errorf("write %s/%s: %s", bkt, key, d.explainWith(cfg, err))
	}
	if !step("Write a test object", start, err, "") {
		return res
	}
	start = time.Now()
	var got []byte
	body, _, _, err := c.core.GetObject(ctx, bkt, key, minio.GetObjectOptions{})
	if err == nil {
		got, err = io.ReadAll(body)
		_ = body.Close()
	}
	if err == nil && !bytes.Equal(got, data) {
		err = fmt.Errorf("read back %d bytes that differ from the %d written: a proxy or the provider changed the data (check for gzip or caching in between)", len(got), len(data))
	} else if err != nil {
		err = fmt.Errorf("read %s/%s: %s", bkt, key, d.explainWith(cfg, err))
	}
	if !step("Read it back", start, err, "") {
		_ = c.core.RemoveObject(ctx, bkt, key, minio.RemoveObjectOptions{})
		return res
	}
	start = time.Now()
	if err = c.core.RemoveObject(ctx, bkt, key, minio.RemoveObjectOptions{}); err != nil {
		err = fmt.Errorf("delete %s/%s: %s (the test object is left behind: delete it by hand)", bkt, key, d.explainWith(cfg, err))
	}
	if !step("Delete it", start, err, "") {
		return res
	}
	res.Ok = true
	mode := "one provider bucket per Kild bucket, named " + cfg.BucketPrefix + "<id>"
	if cfg.SharedBucket != "" {
		mode = "all Kild buckets as folders in " + cfg.SharedBucket
	}
	res.Message = fmt.Sprintf("Connected to %s (%s): %s", cfg.Endpoint, cfg.Region, mode)
	return res
}

// explainWith explains err for a config that is not the running one yet.
func (d *driver) explainWith(cfg Config, err error) string {
	tmp := &driver{env: d.env, opts: d.opts, c: &conn{cfg: cfg}}
	return tmp.explain(err)
}

func randHex() string {
	b := make([]byte, 5)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
