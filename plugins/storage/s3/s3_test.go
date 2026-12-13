package s3

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/component"
	"github.com/lu2000luk/kild/test/conformance"
)

func TestParseEndpoint(t *testing.T) {
	for _, tc := range []struct {
		in, host string
		secure   bool
		bad      bool
	}{
		{"https://s3.eu-central-1.amazonaws.com", "s3.eu-central-1.amazonaws.com", true, false},
		{"http://127.0.0.1:9000/", "127.0.0.1:9000", false, false},
		{"minio.example.com:9000", "minio.example.com:9000", true, false},
		{"", "", false, true},
		{"https://host/bucket", "", false, true},
		{"ftp://host", "", false, true},
	} {
		host, secure, err := parseEndpoint(tc.in)
		if (err != nil) != tc.bad || host != tc.host || secure != tc.secure {
			t.Errorf("parseEndpoint(%q) = %q, %v, %v", tc.in, host, secure, err)
		}
	}
}

func TestNames(t *testing.T) {
	prefix := &conn{cfg: Config{BucketPrefix: "acme-"}}
	if b, p := prefix.loc("kild-01abc"); b != "acme-01abc" || p != "" {
		t.Errorf("prefix mode loc = %q %q", b, p)
	}
	if _, err := prefix.objKey("kild-01abc", markerKey); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("the record key was writable: %v", err)
	}
	if k, err := prefix.objKey("kild-01abc", strings.Repeat("k", 1024)); err != nil || len(k) != 1024 {
		t.Errorf("1024-byte key in prefix mode: %v", err)
	}
	shared := &conn{cfg: Config{SharedBucket: "data"}}
	if b, p := shared.loc("kild-01abc"); b != "data" || p != "kild-01abc/" {
		t.Errorf("shared mode loc = %q %q", b, p)
	}
	if _, err := shared.objKey("kild-01abc", strings.Repeat("k", 1024)); connect.CodeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), "bucketPrefix") {
		t.Errorf("an over-long shared key was accepted or unexplained: %v", err)
	}
	if b, k := shared.markerLoc("kild-01abc"); b != "data" || k != ".kild/buckets/kild-01abc.json" {
		t.Errorf("shared record at %q %q", b, k)
	}
	if partsOf(`"0123-3"`) != 3 || partsOf("abc") != 0 {
		t.Errorf("partsOf")
	}
}

// TestConformanceAgainstEndpoint runs the storage suite against a real store
// when KILD_TEST_S3_CONFIG holds an s/s3 instance config (JSON), e.g. a local
// MinIO: plugins/storage/s3/testdata/minio-conformance.sh does this through kild.
func TestConformanceAgainstEndpoint(t *testing.T) {
	cfg := os.Getenv("KILD_TEST_S3_CONFIG")
	if cfg == "" {
		t.Skip("set KILD_TEST_S3_CONFIG to an s/s3 config to run the suite against a real endpoint")
	}
	results, err := conformance.Run(context.Background(), conformance.Options{Kind: "storage",
		Definition: component.Definition{ID: ID, Mode: component.ModeInProc, Factory: New}, Config: json.RawMessage(cfg)})
	if err != nil {
		t.Fatal(err)
	}
	conformance.Report(t, results)
}
