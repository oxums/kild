package api_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/dr"
)

func TestInstanceExportsThroughAPI(t *testing.T) {
	h := newHarness(t)
	owner := h.setupOwner()
	member := h.user(owner, "bob@example.com", "user")

	member.fails(http.StatusForbidden, "admin_only", "POST", "/v1/instance/exports", map[string]any{})
	owner.fails(http.StatusUnprocessableEntity, "volumes_unavailable", "POST", "/v1/instance/exports", map[string]any{"includeVolumes": true})

	var v dr.ExportView
	if res := owner.do("POST", "/v1/instance/exports", map[string]any{"passphrase": "a long export passphrase"}, &v); res.StatusCode != http.StatusAccepted || (v.State != dr.StateQueued && v.State != dr.StateRunning) {
		t.Fatalf("create: %d %+v", res.StatusCode, v)
	}
	deadline := time.Now().Add(60 * time.Second)
	for v.State == dr.StateQueued || v.State == dr.StateRunning {
		if time.Now().After(deadline) {
			t.Fatalf("export still %s", v.State)
		}
		time.Sleep(100 * time.Millisecond)
		owner.ok("GET", "/v1/instance/exports/"+v.ID, nil, &v)
	}
	if v.State != dr.StateSucceeded || v.SHA256 == "" || v.SizeBytes == 0 || v.KeyID != h.keys.PrimaryID() || !v.HasPassphrase ||
		!strings.Contains(v.ImportCommand, "kild import "+v.FileName) {
		t.Fatalf("export: %+v (error %+v)", v, v.Error)
	}
	var list struct {
		Items []dr.ExportView
		Dir   string
	}
	owner.ok("GET", "/v1/instance/exports", nil, &list)
	if len(list.Items) != 1 || list.Items[0].ID != v.ID || list.Dir == "" {
		t.Fatalf("list: %+v", list)
	}

	res := owner.do("GET", "/v1/instance/exports/"+v.ID+"/download", nil, nil)
	body, _ := io.ReadAll(res.Body)
	sum := sha256.Sum256(body)
	if res.StatusCode != http.StatusOK || hex.EncodeToString(sum[:]) != v.SHA256 || res.Header.Get("X-Kild-Sha256") != v.SHA256 {
		t.Fatalf("download: %d, %d bytes", res.StatusCode, len(body))
	}
	hdr, payload, err := dr.OpenArchive(bytes.NewReader(body), dr.Keys{Master: h.keys.PrimaryKey()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(io.Discard, payload); err != nil || hdr.SchemaVersion == 0 {
		t.Fatalf("archive: %v %+v", err, hdr)
	}
	if res := owner.do("GET", "/v1/instance/exports/"+v.ID+"/download", nil, nil, "Range: bytes=10-"); res.StatusCode != http.StatusPartialContent {
		t.Fatalf("range: %d", res.StatusCode)
	}
	if res := member.do("GET", "/v1/instance/exports/"+v.ID+"/download", nil, nil); res.StatusCode != http.StatusForbidden {
		t.Fatalf("member download: %d", res.StatusCode)
	}

	var info dr.StoreInfo
	owner.ok("GET", "/v1/instance/store", nil, &info)
	if info.Engine != "sqlite" || info.SchemaVersion == 0 || info.ServerVersion == "" {
		t.Fatalf("store info: %+v", info)
	}

	owner.fails(http.StatusPreconditionRequired, "confirmation_required", "DELETE", "/v1/instance/exports/"+v.ID, nil)
	if res := owner.do("DELETE", "/v1/instance/exports/"+v.ID+"?confirm=true", nil, nil); res.StatusCode != http.StatusNoContent {
		t.Fatalf("delete: %d", res.StatusCode)
	}
	owner.fails(http.StatusNotFound, "not_found", "GET", "/v1/instance/exports/"+v.ID, nil)
}
