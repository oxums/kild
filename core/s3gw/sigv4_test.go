package s3gw

import (
	"bytes"
	"encoding/binary"
	"net/http"
	"net/url"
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

func awsSign(method, path string, query url.Values, hdr map[string]string, payload string) string {
	var signed []string
	for k := range hdr {
		signed = append(signed, k)
	}
	slices.Sort(signed)
	creq := canonicalRequest(method, path, canonicalQuery(query, ""), signed, func(n string) []string { return []string{hdr[n]} }, payload)
	return signature(signingKey(awsSecret, "20130524", "us-east-1", "s3"), stringToSign("20130524T000000Z", "20130524/us-east-1/s3/aws4_request", creq))
}

func TestSigV4AWSVectors(t *testing.T) {
	cases := []struct {
		name, method, path string
		query              url.Values
		hdr                map[string]string
		payload, want      string
	}{
		{"GET Object", "GET", "/test.txt", nil,
			map[string]string{"host": "examplebucket.s3.amazonaws.com", "range": "bytes=0-9", "x-amz-content-sha256": emptySHA256, "x-amz-date": "20130524T000000Z"},
			emptySHA256, "f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41"},
		{"PUT Object", "PUT", "/test$file.text", nil,
			map[string]string{"date": "Fri, 24 May 2013 00:00:00 GMT", "host": "examplebucket.s3.amazonaws.com", "x-amz-content-sha256": "44ce7dd67c959e0d3524ffac1771dfbba87d2b6b4b4e99e42034a8b803f8b072",
				"x-amz-date": "20130524T000000Z", "x-amz-storage-class": "REDUCED_REDUNDANCY"},
			"44ce7dd67c959e0d3524ffac1771dfbba87d2b6b4b4e99e42034a8b803f8b072", "98ad721746da40c64f1a55b78f14c238d841ea1380cd77a1b5971af0ece108bd"},
		{"GET Bucket Lifecycle", "GET", "/", url.Values{"lifecycle": {""}},
			map[string]string{"host": "examplebucket.s3.amazonaws.com", "x-amz-content-sha256": emptySHA256, "x-amz-date": "20130524T000000Z"},
			emptySHA256, "fea454ca298b7da1c68078a5d1bdbfbbe0d65c699e0f91ac7a200a0136783543"},
		{"GET Bucket (List Objects)", "GET", "/", url.Values{"max-keys": {"2"}, "prefix": {"J"}},
			map[string]string{"host": "examplebucket.s3.amazonaws.com", "x-amz-content-sha256": emptySHA256, "x-amz-date": "20130524T000000Z"},
			emptySHA256, "34b48302e7b5fa45bde8084f4b7868a86f0a534bc59db6670ed5711ef69dc6f7"},
	}
	for _, c := range cases {
		if got := awsSign(c.method, c.path, c.query, c.hdr, c.payload); got != c.want {
			t.Errorf("%s: signature %s, want %s", c.name, got, c.want)
		}
	}
}

func TestPresignAWSVector(t *testing.T) {
	u, err := Presign(PresignInput{Key: Key{AccessKeyID: awsID, Secret: awsSecret}, Endpoint: "https://examplebucket.s3.amazonaws.com",
		Region: "us-east-1", Bucket: "examplebucket", Object: "test.txt", Method: "GET", Expires: 86400 * time.Second, Now: awsTime})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(u, "X-Amz-Signature=aeeed9bbccd4d02ee5c0109b86d86835f995330da4c265957d157751f604d404") {
		t.Fatalf("presigned URL %s does not carry AWS's example signature", u)
	}
	if !strings.HasPrefix(u, "https://examplebucket.s3.amazonaws.com/test.txt?") {
		t.Fatalf("presigned URL %s is not virtual-host style", u)
	}
}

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

func TestChecksumVectors(t *testing.T) {
	check := []byte("123456789")
	sum := func(algo string) []byte { h := newChecksum(algo); h.Write(check); return h.Sum(nil) }
	if got := binary.BigEndian.Uint32(sum("crc32")); got != 0xCBF43926 {
		t.Errorf("crc32 = %#x", got)
	}
	if got := binary.BigEndian.Uint32(sum("crc32c")); got != 0xE3069283 {
		t.Errorf("crc32c = %#x", got)
	}
	if got := binary.BigEndian.Uint64(sum("crc64nvme")); got != 0xAE8B14860A799888 {
		t.Errorf("crc64nvme = %#x (want the CRC-64/NVME check value)", got)
	}
}

func TestURIEncode(t *testing.T) {
	if got := uriEncode("a b/c~d+é*", true); got != "a%20b/c~d%2B%C3%A9%2A" {
		t.Fatal(got)
	}
	if got := uriEncode("a/b", false); got != "a%2Fb" {
		t.Fatal(got)
	}
}
