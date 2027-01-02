// Package r2 is s/r2: Kild buckets on Cloudflare R2. It is s/s3 with R2's
// endpoint, region and limits (docs/24-p2-storage.md, "Storage components").
//
// R2 specifics (Cloudflare's S3 API compatibility and limits pages):
//
//   - The endpoint is https://<account id>.r2.cloudflarestorage.com, with
//     .eu. or .fedramp. before r2 for jurisdiction-restricted buckets. The
//     region is always "auto" (us-east-1 and empty are aliases).
//   - Multipart: every part but the last must be the same size, at least
//     5 MiB; at most 10,000 parts; objects up to 4.995 TiB, single PUTs up to
//     5 GiB. CopyObject copies at most 5 GiB per call.
//   - No object ACLs; storage classes are Standard and Infrequent Access only;
//     no object tagging, Object Lock or versioning.
//   - Tokens: Cloudflare dashboard → R2 → Manage API tokens → Create API token,
//     permission "Object Read & Write". A token scoped to specific buckets
//     cannot create buckets: use sharedBucket mode with that one bucket, or an
//     "Admin Read & Write" token for bucketPrefix mode.
package r2

import (
	"encoding/json"
	"fmt"
	"regexp"

	"github.com/oxums/kild/plugins/storage/s3"
	sdk "github.com/oxums/kild/sdk/go"
)

const ID = "s/r2"

func init() { sdk.Register(ID, New) }

// Config is the instance config.
type Config struct {
	AccountID             string  `json:"accountId"`
	AccessKeyID           string  `json:"accessKeyId"`
	SecretAccessKey       string  `json:"secretAccessKey"`
	Jurisdiction          string  `json:"jurisdiction"`
	BucketPrefix          string  `json:"bucketPrefix"`
	SharedBucket          string  `json:"sharedBucket"`
	TestBucket            string  `json:"testBucket"`
	EndpointOverride      string  `json:"endpointOverride"`
	ConnectTimeoutSeconds float64 `json:"connectTimeoutSeconds"`
	RequestTimeoutSeconds float64 `json:"requestTimeoutSeconds"`
	PartSizeMiB           float64 `json:"partSizeMiB"`
	UsageCacheSeconds     float64 `json:"usageCacheSeconds"`
	BucketCacheSeconds    float64 `json:"bucketCacheSeconds"`
	ReadChunkKiB          int     `json:"readChunkKiB"`
}

var instanceSchema = []byte(`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "title": "Cloudflare R2 buckets",
  "properties": {
    "accountId": {"type": "string", "default": "", "title": "Account ID", "pattern": "^([0-9a-f]{32})?$",
      "description": "Your Cloudflare account ID (32 hex characters): Cloudflare dashboard → R2 → Account details.",
      "x-ui": {"group": "Connection", "order": 1, "placeholder": "0123456789abcdef0123456789abcdef"}},
    "accessKeyId": {"type": "string", "writeOnly": true, "x-secret": true, "title": "Access key ID",
      "description": "From R2 → Manage API tokens → Create API token (Object Read & Write). Shown once when the token is made.",
      "x-ui": {"group": "Connection", "order": 2}},
    "secretAccessKey": {"type": "string", "writeOnly": true, "x-secret": true, "title": "Secret access key",
      "x-ui": {"group": "Connection", "order": 3, "widget": "password"}},
    "jurisdiction": {"type": "string", "enum": ["default", "eu", "fedramp"], "default": "default", "title": "Jurisdiction",
      "description": "Where the buckets' data must stay. eu and fedramp buckets use their own endpoint; a bucket's jurisdiction is fixed when it is created.",
      "x-ui": {"group": "Connection", "order": 4, "widget": "radio"}},
    "bucketPrefix": {"type": "string", "default": "kild-", "title": "Bucket name prefix", "maxLength": 32, "pattern": "^[a-z0-9][a-z0-9-]*$",
      "description": "Each Kild bucket becomes an R2 bucket named this prefix plus its id. Needs a token that may create buckets (Admin Read & Write). Ignored when a shared bucket is set.",
      "x-ui": {"group": "Buckets", "order": 5}},
    "sharedBucket": {"type": "string", "default": "", "title": "Shared bucket",
      "description": "Keep every Kild bucket as a folder in this one existing R2 bucket, so a token scoped to that bucket is enough. Object keys are then limited to 992 bytes.",
      "x-ui": {"group": "Buckets", "order": 6, "placeholder": "my-kild-data"}},
    "testBucket": {"type": "string", "default": "", "title": "Test bucket",
      "description": "Test connection writes, reads and deletes one small object here. Empty: the shared bucket, or a temporary bucket made and removed with the prefix.",
      "x-ui": {"group": "Buckets", "order": 7}},
    "endpointOverride": {"type": "string", "default": "", "title": "Endpoint override (testing only)",
      "description": "Talk to this S3 URL instead of R2, e.g. http://127.0.0.1:19310 for a local MinIO in conformance tests. Leave empty in production: the endpoint comes from the account ID and jurisdiction.",
      "x-ui": {"group": "Advanced", "order": 8, "advanced": true}},
    "connectTimeoutSeconds": {"type": "number", "default": 10, "minimum": 1, "maximum": 300, "title": "Connect timeout",
      "x-ui": {"group": "Advanced", "order": 9, "unit": "s", "advanced": true}},
    "requestTimeoutSeconds": {"type": "number", "default": 60, "minimum": 1, "maximum": 3600, "title": "Request timeout",
      "description": "Longest a metadata call may take, and how long to wait for a response to start. Data transfers are not cut off.",
      "x-ui": {"group": "Advanced", "order": 10, "unit": "s", "advanced": true}},
    "partSizeMiB": {"type": "number", "default": 16, "minimum": 5, "maximum": 5120, "title": "Part size",
      "description": "Part size used when one upload has to be sent in parts (objects over 5 GiB). R2 needs every part but the last to be this same size.",
      "x-ui": {"group": "Advanced", "order": 11, "unit": "MiB", "advanced": true}},
    "usageCacheSeconds": {"type": "number", "default": 300, "minimum": 0, "maximum": 86400, "title": "Usage cache",
      "description": "Measuring a bucket lists every object (Class A operations on R2); results are reused for this long.",
      "x-ui": {"group": "Advanced", "order": 12, "unit": "s", "advanced": true}},
    "bucketCacheSeconds": {"type": "number", "default": 60, "minimum": 0, "maximum": 86400, "title": "Bucket record cache",
      "x-ui": {"group": "Advanced", "order": 13, "unit": "s", "advanced": true}},
    "readChunkKiB": {"type": "integer", "default": 1024, "minimum": 4, "maximum": 16384, "title": "Read chunk",
      "x-ui": {"group": "Advanced", "order": 14, "unit": "KiB", "advanced": true}}
  }
}`)

var accountPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

// Endpoint is R2's S3 endpoint for an account and jurisdiction.
func Endpoint(account, jurisdiction string) string {
	switch jurisdiction {
	case "eu", "fedramp":
		return fmt.Sprintf("https://%s.%s.r2.cloudflarestorage.com", account, jurisdiction)
	}
	return fmt.Sprintf("https://%s.r2.cloudflarestorage.com", account)
}

func decode(raw json.RawMessage) (s3.Config, error) {
	c, err := sdk.Decode[Config](raw)
	if err != nil {
		return s3.Config{}, err
	}
	ep := c.EndpointOverride
	if ep == "" && accountPattern.MatchString(c.AccountID) {
		ep = Endpoint(c.AccountID, c.Jurisdiction)
	} // else empty: Configure says to set the account ID (MissingEndpoint)
	return s3.Config{Endpoint: ep, Region: "auto", AccessKeyID: c.AccessKeyID, SecretAccessKey: c.SecretAccessKey, PathStyle: "auto",
		BucketPrefix: c.BucketPrefix, SharedBucket: c.SharedBucket, TestBucket: c.TestBucket,
		ConnectTimeoutSeconds: c.ConnectTimeoutSeconds, RequestTimeoutSeconds: c.RequestTimeoutSeconds, PartSizeMiB: c.PartSizeMiB,
		UsageCacheSeconds: c.UsageCacheSeconds, BucketCacheSeconds: c.BucketCacheSeconds, ReadChunkKiB: c.ReadChunkKiB}, nil
}

// New is s/r2's Factory.
var New = s3.NewWith(s3.Options{ID: ID, DisplayName: "Cloudflare R2 buckets", Icon: "svgl:cloudflare", Provider: "R2",
	MissingEndpoint: "account ID is missing: copy the 32-character account ID from the Cloudflare dashboard (R2 → Account details) into accountId",
	Description:     "Buckets on Cloudflare R2: no egress fees, region auto. One R2 bucket per Kild bucket, or all in one shared bucket with a bucket-scoped token.",
	DocsURL:         "docs/24-p2-storage.md#storage-components", Schema: instanceSchema, Decode: decode,
	CopyMaxBytes: 5 << 30, MaxObjectBytes: 4995 * (1 << 40) / 1000, // 4.995 TiB
	Notes: []string{
		"R2: every multipart part but the last must be the same size (at least 5 MiB, at most 10,000 parts)",
		"R2: CopyObject copies at most 5 GiB per call; larger objects are copied by reading and writing them",
		"R2: no object ACLs; storage classes are Standard and Infrequent Access only",
	}})
