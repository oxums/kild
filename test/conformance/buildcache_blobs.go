package conformance

// Tool cache blob scenarios (D206): only for components that declare
// tool_caches; the others must answer Unimplemented (or nothing at all) and
// are skipped.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"sync"

	"connectrpc.com/connect"

	buildcachev1 "github.com/lu2000luk/kild/gen/kild/buildcache/v1"
)

func blobsOn(t *T) bool {
	res, err := buildcacheClient(t).GetCapabilities(t.Context(), connect.NewRequest(&buildcachev1.GetCapabilitiesRequest{}))
	t.Must(err, "GetCapabilities")
	return res.Msg.Capabilities.GetToolCaches()
}

func blobKey(t *T, key string) *buildcachev1.BlobKey {
	ws := "conf-ws-" + randID()
	t.Cleanup(func() {
		_, _ = buildcacheClient(t).BlobDelete(t.Context(), connect.NewRequest(&buildcachev1.BlobDeleteRequest{Key: &buildcachev1.BlobKey{WorkspaceId: ws}}))
	})
	return &buildcachev1.BlobKey{WorkspaceId: ws, ProjectId: "p1", Tool: "bazel", Scope: "shared", Key: key}
}

func hexSHA(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// blobPut uploads body in chunks of 1000 bytes; cut stops after that many bytes without finishing.
func blobPut(t *T, k *buildcachev1.BlobKey, size int64, sha string, body []byte, meta map[string]string) (*buildcachev1.BlobInfo, error) {
	s := buildcacheClient(t).BlobPut(t.Context())
	if err := s.Send(&buildcachev1.BlobPutRequest{Part: &buildcachev1.BlobPutRequest_Header{Header: &buildcachev1.BlobPutHeader{Key: k, Size: size, Sha256: sha, Meta: meta}}}); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	for len(body) > 0 {
		n := min(len(body), 1000)
		if err := s.Send(&buildcachev1.BlobPutRequest{Part: &buildcachev1.BlobPutRequest_Chunk{Chunk: body[:n]}}); err != nil {
			break // the server answered early (a refusal): CloseAndReceive has it
		}
		body = body[n:]
	}
	res, err := s.CloseAndReceive()
	if err != nil {
		return nil, err
	}
	return res.Msg.Info, nil
}

func blobRead(t *T, k *buildcachev1.BlobKey) (*buildcachev1.BlobInfo, []byte, error) {
	s, err := buildcacheClient(t).BlobGet(t.Context(), connect.NewRequest(&buildcachev1.BlobGetRequest{Key: k}))
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = s.Close() }()
	var in *buildcachev1.BlobInfo
	var buf bytes.Buffer
	for s.Receive() {
		switch p := s.Msg().Part.(type) {
		case *buildcachev1.BlobGetResponse_Info:
			in = p.Info
		case *buildcachev1.BlobGetResponse_Chunk:
			buf.Write(p.Chunk)
		}
	}
	return in, buf.Bytes(), s.Err()
}

func init() {
	Register("buildcache",
		Scenario{Name: "blobs", Description: "tool cache blobs: put, stat, get, delete, with meta; a missing blob is NotFound", Run: func(t *T) {
			if !blobsOn(t) {
				t.Skipf("tool_caches is false")
			}
			c := buildcacheClient(t)
			body := bytes.Repeat([]byte("kild tool cache "), 700) // several chunks
			k := blobKey(t, "ac/"+hexSHA([]byte("x")))
			in, err := blobPut(t, k, int64(len(body)), hexSHA(body), body, map[string]string{"tag": "abc"})
			t.Must(err, "BlobPut")
			if in.GetSize() != uint64(len(body)) || in.GetSha256() != hexSHA(body) {
				t.Errorf("put info %v", in)
			}
			st, err := c.BlobStat(t.Context(), connect.NewRequest(&buildcachev1.BlobStatRequest{Key: k}))
			t.Must(err, "BlobStat")
			if !st.Msg.Found || st.Msg.Info.GetSize() != uint64(len(body)) || st.Msg.Info.GetMeta()["tag"] != "abc" {
				t.Errorf("stat %v", st.Msg)
			}
			got, data, err := blobRead(t, k)
			t.Must(err, "BlobGet")
			if !bytes.Equal(data, body) || got.GetMeta()["tag"] != "abc" {
				t.Errorf("read %d bytes (want %d), meta %v", len(data), len(body), got.GetMeta())
			}
			pre := &buildcachev1.BlobKey{WorkspaceId: k.WorkspaceId, ProjectId: k.ProjectId}
			sum, err := c.BlobStat(t.Context(), connect.NewRequest(&buildcachev1.BlobStatRequest{Key: pre}))
			t.Must(err, "BlobStat prefix")
			if n := sum.Msg.Bytes; sum.Msg.Entries != 1 || n < uint64(len(body)) || n > uint64(len(body))+4096 { // what the store holds: a file store adds a small record per blob
				t.Errorf("prefix stat %v", sum.Msg)
			}
			del, err := c.BlobDelete(t.Context(), connect.NewRequest(&buildcachev1.BlobDeleteRequest{Key: k}))
			t.Must(err, "BlobDelete")
			if del.Msg.Removed != 1 {
				t.Errorf("delete %v", del.Msg)
			}
			if _, _, err := blobRead(t, k); connect.CodeOf(err) != connect.CodeNotFound {
				t.Errorf("a deleted blob reads as %v, want NotFound", err)
			}
		}},
		Scenario{Name: "blob-atomic", Description: "a cut or mismatched upload stores nothing; a bad key, a missing workspace and an oversized blob are refused", Run: func(t *T) {
			if !blobsOn(t) {
				t.Skipf("tool_caches is false")
			}
			c := buildcacheClient(t)
			body := bytes.Repeat([]byte{7}, 5000)
			k := blobKey(t, "cut")
			if _, err := blobPut(t, k, 10_000, "", body, nil); err == nil {
				t.Errorf("an upload shorter than its size was accepted")
			}
			k2 := blobKey(t, "hash")
			if _, err := blobPut(t, k2, int64(len(body)), hexSHA([]byte("other")), body, nil); connect.CodeOf(err) != connect.CodeInvalidArgument {
				t.Errorf("a body that does not match its SHA-256: %v, want InvalidArgument", err)
			}
			for _, x := range []*buildcachev1.BlobKey{k, k2} {
				st, err := c.BlobStat(t.Context(), connect.NewRequest(&buildcachev1.BlobStatRequest{Key: x}))
				t.Must(err, "BlobStat")
				if st.Msg.Found {
					t.Errorf("a refused upload left a readable blob at %q", x.Key)
				}
			}
			for _, bad := range []string{"../etc/passwd", "a/../b", "a//b", "/abs", "sp ace", ""} {
				if _, err := blobPut(t, blobKey(t, bad), 1, "", []byte("x"), nil); connect.CodeOf(err) != connect.CodeInvalidArgument {
					t.Errorf("key %q: %v, want InvalidArgument", bad, err)
				}
			}
			if _, err := blobPut(t, &buildcachev1.BlobKey{Tool: "go", Key: "x"}, 1, "", []byte("x"), nil); connect.CodeOf(err) != connect.CodeInvalidArgument {
				t.Errorf("no workspace: %v, want InvalidArgument", err)
			}
			s := c.BlobPut(t.Context())
			_ = s.Send(&buildcachev1.BlobPutRequest{Part: &buildcachev1.BlobPutRequest_Header{Header: &buildcachev1.BlobPutHeader{Key: blobKey(t, "big"), Size: 1 << 20, MaxBytes: 1024}}})
			if _, err := s.CloseAndReceive(); connect.CodeOf(err) != connect.CodeResourceExhausted {
				t.Errorf("a blob over max_bytes: %v, want ResourceExhausted", err)
			}
		}},
		Scenario{Name: "blob-concurrent", Description: "two writers of one key both succeed and the blob is one of them, whole", Run: func(t *T) {
			if !blobsOn(t) {
				t.Skipf("tool_caches is false")
			}
			k := blobKey(t, "race")
			a, b := bytes.Repeat([]byte("a"), 64<<10), bytes.Repeat([]byte("b"), 64<<10)
			var wg sync.WaitGroup
			errs := make([]error, 2)
			for i, body := range [][]byte{a, b} {
				wg.Add(1)
				go func() {
					defer wg.Done()
					_, errs[i] = blobPut(t, k, int64(len(body)), hexSHA(body), body, nil)
				}()
			}
			wg.Wait()
			for i, err := range errs {
				t.Must(err, fmt.Sprintf("writer %d", i))
			}
			_, got, err := blobRead(t, k)
			t.Must(err, "BlobGet")
			if !bytes.Equal(got, a) && !bytes.Equal(got, b) {
				t.Errorf("the blob is a mix of both writes (%d bytes)", len(got))
			}
		}},
		Scenario{Name: "blob-prune", Description: "BlobDelete with max_bytes keeps the most recently used blobs; an empty key clears the prefix", Run: func(t *T) {
			if !blobsOn(t) {
				t.Skipf("tool_caches is false")
			}
			c := buildcacheClient(t)
			k := blobKey(t, "one")
			for i := range 3 {
				x := &buildcachev1.BlobKey{WorkspaceId: k.WorkspaceId, ProjectId: "p1", Tool: "nx", Scope: "shared", Key: fmt.Sprintf("k%d", i)}
				_, err := blobPut(t, x, 100, "", bytes.Repeat([]byte{byte(i)}, 100), nil)
				t.Must(err, "BlobPut")
			}
			pre := &buildcachev1.BlobKey{WorkspaceId: k.WorkspaceId, ProjectId: "p1", Tool: "nx"}
			res, err := c.BlobDelete(t.Context(), connect.NewRequest(&buildcachev1.BlobDeleteRequest{Key: pre, MaxBytes: 150}))
			t.Must(err, "BlobDelete prune")
			st, err := c.BlobStat(t.Context(), connect.NewRequest(&buildcachev1.BlobStatRequest{Key: pre}))
			t.Must(err, "BlobStat")
			if st.Msg.Bytes > 150 || res.Msg.Removed < 2 {
				t.Errorf("after pruning to 150 bytes: %d bytes left, %d removed", st.Msg.Bytes, res.Msg.Removed)
			}
			_, err = c.BlobDelete(t.Context(), connect.NewRequest(&buildcachev1.BlobDeleteRequest{Key: pre}))
			t.Must(err, "BlobDelete prefix")
			if st, _ := c.BlobStat(t.Context(), connect.NewRequest(&buildcachev1.BlobStatRequest{Key: pre})); st.Msg.GetEntries() != 0 {
				t.Errorf("blobs left after clearing the prefix: %v", st.Msg)
			}
		}},
	)
}
