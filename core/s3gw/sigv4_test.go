package s3gw

import (
	"bytes"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// AWS's published examples: "Examples: Signature Calculations in AWS
// Signature Version 4" (header auth), "Example: Presigned URL" (query auth)
// and "Example: PUT Object" in "Transferring Payload in Multiple Chunks".
// Key AKIAIOSFODNN7EXAMPLE / wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY,
// 2013-05-24T00:00:00Z, us-east-1.

var awsTime = time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC)

// The AWS example requests, replayed through the gateway (virtual-host style,
// clock pinned to the example's time): AWS's own signatures must pass.
func TestGatewayAcceptsAWSExampleRequests(t *testing.T) {
	e := newEnv(t)
	e.gw.host = "s3.amazonaws.com"
	e.gw.now = func() time.Time { return awsTime.Add(time.Minute) }
	e.store.buckets["kild-example"]["test.txt"] = &memObject{info: infoFrom("test.txt", nil, []byte("0123456789abcdef"), md5hex([]byte("0123456789abcdef")), 0), data: []byte("0123456789abcdef")}

	r := mustReq(t, "GET", e.srv.URL+"/test.txt", nil)
	r.Host = "examplebucket.s3.amazonaws.com"
	r.Header.Set("Range", "bytes=0-9")
	r.Header.Set("x-amz-content-sha256", emptySHA256)
	r.Header.Set("x-amz-date", "20130524T000000Z")
	r.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request,SignedHeaders=host;range;x-amz-content-sha256;x-amz-date,Signature=f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41")
	status, body, _ := do(t, r)
	if status != http.StatusPartialContent || body != "0123456789" {
		t.Fatalf("AWS GET Object example: %d %q", status, body)
	}

	r = mustReq(t, "GET", e.srv.URL+"/test.txt?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=AKIAIOSFODNN7EXAMPLE%2F20130524%2Fus-east-1%2Fs3%2Faws4_request&X-Amz-Date=20130524T000000Z&X-Amz-Expires=86400&X-Amz-SignedHeaders=host&X-Amz-Signature=aeeed9bbccd4d02ee5c0109b86d86835f995330da4c265957d157751f604d404", nil)
	r.Host = "examplebucket.s3.amazonaws.com"
	if status, body, _ := do(t, r); status != http.StatusOK || body != "0123456789abcdef" {
		t.Fatalf("AWS presigned URL example: %d %q", status, body)
	}

	// The same URL a day and a minute later has expired.
	e.gw.now = func() time.Time { return awsTime.Add(24*time.Hour + time.Minute) }
	r.Header = http.Header{}
	status, body, _ = do(t, r)
	wantCode(t, status, body, http.StatusForbidden, "AccessDenied")
	if !strings.Contains(body, "expired") {
		t.Fatalf("expired presign message: %s", body)
	}
}

// AWS "Example: PUT Object" with STREAMING-AWS4-HMAC-SHA256-PAYLOAD: 66560
// bytes of 'a' in 64 KiB chunks, with AWS's published seed and chunk signatures.
func TestGatewayAcceptsAWSStreamingExample(t *testing.T) {
	e := newEnv(t)
	e.gw.now = func() time.Time { return awsTime }
	chunk := func(n int, sig string) []byte {
		var b bytes.Buffer
		b.WriteString(strconv.FormatInt(int64(n), 16) + ";chunk-signature=" + sig + "\r\n")
		b.Write(bytes.Repeat([]byte{'a'}, n))
		b.WriteString("\r\n")
		return b.Bytes()
	}
	body := slices.Concat(
		chunk(65536, "ad80c730a21e5b8d04586a2213dd63b9a0e99e0e2307b0ade35a65485a288648"),
		chunk(1024, "0055627c9e194cb4542bae2aa5492e3c1575bbb81b612b7d234b86a503ef5497"),
		chunk(0, "b6c6ea8a5354eaf15b3cb7646744f4275b71ea724fed81ceb9323e279d449df9"),
	)
	if len(body) != 66824 {
		t.Fatalf("encoded body is %d bytes, AWS says 66824", len(body))
	}
	put := func(body []byte) (int, string) {
		r := mustReq(t, "PUT", e.srv.URL+"/examplebucket/chunkObject.txt", body)
		r.Host = "s3.amazonaws.com"
		r.Header.Set("x-amz-date", "20130524T000000Z")
		r.Header.Set("x-amz-storage-class", "REDUCED_REDUNDANCY")
		r.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request,SignedHeaders=content-encoding;content-length;host;x-amz-content-sha256;x-amz-date;x-amz-decoded-content-length;x-amz-storage-class,Signature=4f232c4386841ef735655705268965c44a0e4690baa4adea153f7db9fa80a0a9")
		r.Header.Set("x-amz-content-sha256", "STREAMING-AWS4-HMAC-SHA256-PAYLOAD")
		r.Header.Set("Content-Encoding", "aws-chunked")
		r.Header.Set("x-amz-decoded-content-length", "66560")
		status, rb, _ := do(t, r)
		return status, rb
	}
	if status, rb := put(body); status != http.StatusOK {
		t.Fatalf("AWS streaming example refused: %d %s", status, rb)
	}
	o := e.store.buckets["kild-example"]["chunkObject.txt"]
	if o == nil || !bytes.Equal(o.data, bytes.Repeat([]byte{'a'}, 66560)) || o.info.ContentEncoding != "" {
		t.Fatalf("stored object wrong: %+v", o)
	}
	// One flipped data byte in chunk 2 breaks its signature: nothing is stored.
	delete(e.store.buckets["kild-example"], "chunkObject.txt")
	bad := slices.Clone(body)
	bad[88+65538+86+10] = 'b'
	status, rb := put(bad)
	wantCode(t, status, rb, http.StatusForbidden, "SignatureDoesNotMatch")
	if e.store.buckets["kild-example"]["chunkObject.txt"] != nil {
		t.Fatal("an object with a bad chunk signature was committed")
	}
}
