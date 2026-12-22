package s3gw

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const (
	vectorKey    = "AKIDEXAMPLE"
	vectorSecret = "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY" //nolint:gosec // the public example key of AWS's test suite
)

var vectorNow = time.Date(2015, 8, 30, 12, 36, 0, 0, time.UTC)

// verify runs VerifySigV4 and reports whether the body was read.
func verify(r *http.Request, service, body string, now time.Time) (key, region string, read bool, err error) {
	key, region, err = VerifySigV4(r, service, func() ([]byte, error) { read = true; return []byte(body), nil }, now, 15*time.Minute, func(k string) string {
		if k == vectorKey {
			return vectorSecret
		}
		return ""
	})
	return key, region, read, err
}

// TestVerifyAWSVectors checks signatures AWS published in its Signature
// Version 4 test suite (aws-sig-v4-test-suite: get-vanilla, post-vanilla and
// post-x-www-form-urlencoded).
func TestVerifyAWSVectors(t *testing.T) {
	for _, x := range []struct{ name, method, signed, sig, contentType, body string }{
		{"get-vanilla", "GET", "host;x-amz-date", "5fa00fa31553b73ebf1942676e86291e8372ff2a2260956d9b8aae1d763fbf31", "", ""},
		{"post-vanilla", "POST", "host;x-amz-date", "5da7c1a2acd57cee7505fc6676e4e544621c30862966e37dddb68e92efbe5d6b", "", ""},
		{"post-x-www-form-urlencoded", "POST", "content-type;host;x-amz-date", "ff11897932ad3f4e8b18135d722051e5ac45fc38421b1da7b9d196a0fe09473a", "application/x-www-form-urlencoded", "Param1=value1"},
	} {
		request := func() *http.Request {
			r := httptest.NewRequest(x.method, "http://example.amazonaws.com/", strings.NewReader(x.body))
			r.Header.Set("X-Amz-Date", "20150830T123600Z")
			if x.contentType != "" {
				r.Header.Set("Content-Type", x.contentType)
			}
			r.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+vectorKey+"/20150830/us-east-1/service/aws4_request, SignedHeaders="+x.signed+", Signature="+x.sig)
			return r
		}
		key, region, _, err := verify(request(), "service", x.body, vectorNow)
		if err != nil || key != vectorKey || region != "us-east-1" {
			t.Errorf("%s: %q %q %v", x.name, key, region, err)
		}
		for what, change := range map[string]func(r *http.Request) (body string){
			"body":   func(*http.Request) string { return x.body + "x" },
			"host":   func(r *http.Request) string { r.Host = "other.example.com"; return x.body },
			"path":   func(r *http.Request) string { r.URL.Path = "/other"; return x.body },
			"query":  func(r *http.Request) string { r.URL.RawQuery = "a=b"; return x.body },
			"method": func(r *http.Request) string { r.Method = "PUT"; return x.body },
			"date":   func(r *http.Request) string { r.Header.Set("X-Amz-Date", "20150830T123601Z"); return x.body },
		} {
			r := request()
			body := change(r)
			if _, _, _, err := verify(r, "service", body, vectorNow); code(err) != "SignatureDoesNotMatch" {
				t.Errorf("%s with another %s: %v", x.name, what, err)
			}
		}
	}
}

func code(err error) string {
	var e *SigError
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}

// signed is a request to an SQS-like service, signed with the gateway's own helpers.
func signed(body string, at time.Time, accessKey, secret string, headers map[string]string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "http://kild-queue.internal/", strings.NewReader(body))
	r.Header.Set("X-Amz-Date", at.UTC().Format(amzDateFormat))
	names := []string{"host", "x-amz-date"}
	payload := sha256Hex([]byte(body))
	for k, v := range headers {
		r.Header.Set(k, v)
		if strings.EqualFold(k, "X-Amz-Content-Sha256") {
			payload = v
			names = []string{"host", "x-amz-content-sha256", "x-amz-date"}
		}
	}
	ah := authHeader{cred: credential{accessKey: accessKey, date: at.UTC().Format("20060102"), region: "eu-west-1", service: "sqs"}, signed: names}
	_, _, sig := headerSignature(r, ah, secret, r.Header.Get("X-Amz-Date"), payload)
	r.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+accessKey+"/"+ah.cred.scope()+", SignedHeaders="+strings.Join(names, ";")+", Signature="+sig)
	return r
}

// TestVerifyRefusals: each refusal has AWS's code, and nothing is read from a
// stranger's request.
func TestVerifyRefusals(t *testing.T) {
	const body = `{"QueueUrl":"x"}`
	with := func(change func(r *http.Request)) *http.Request {
		r := signed(body, vectorNow, vectorKey, vectorSecret, nil)
		change(r)
		return r
	}
	auth := func(from, to string) *http.Request {
		return with(func(r *http.Request) {
			r.Header.Set("Authorization", strings.Replace(r.Header.Get("Authorization"), from, to, 1))
		})
	}
	for _, x := range []struct {
		what, code string
		read       bool
		r          *http.Request
	}{
		{"as signed", "", true, with(func(*http.Request) {})},
		{"payload hash", "", true, signed(body, vectorNow, vectorKey, vectorSecret, map[string]string{"X-Amz-Content-Sha256": sha256Hex([]byte(body))})},
		{"unsigned payload", "", true, signed(body, vectorNow, vectorKey, vectorSecret, map[string]string{"X-Amz-Content-Sha256": unsignedPayload})},
		{"wrong payload hash", "SignatureDoesNotMatch", true, signed(body, vectorNow, vectorKey, vectorSecret, map[string]string{"X-Amz-Content-Sha256": sha256Hex([]byte("other"))})},
		{"no Authorization", "MissingAuthenticationToken", false, with(func(r *http.Request) { r.Header.Del("Authorization") })},
		{"a bearer token", "IncompleteSignature", false, with(func(r *http.Request) { r.Header.Set("Authorization", "Bearer x") })},
		{"no signature", "IncompleteSignature", false, auth("Signature=", "Sig=")},
		{"another service", "IncompleteSignature", false, auth("/sqs/", "/s3/")},
		{"host not signed", "IncompleteSignature", false, auth("SignedHeaders=host;", "SignedHeaders=")},
		{"no date", "IncompleteSignature", false, with(func(r *http.Request) { r.Header.Del("X-Amz-Date") })},
		{"date of another day", "IncompleteSignature", false, with(func(r *http.Request) { r.Header.Set("X-Amz-Date", "20150831T000100Z") })},
		{"old", "RequestTimeTooSkewed", false, signed(body, vectorNow.Add(-16*time.Minute), vectorKey, vectorSecret, nil)},
		{"early", "RequestTimeTooSkewed", false, signed(body, vectorNow.Add(16*time.Minute), vectorKey, vectorSecret, nil)},
		{"just in time", "", true, signed(body, vectorNow.Add(-15*time.Minute), vectorKey, vectorSecret, nil)},
		{"unknown key", "InvalidClientTokenId", false, signed(body, vectorNow, "AKIDOTHER", vectorSecret, nil)},
		{"wrong secret", "SignatureDoesNotMatch", true, signed(body, vectorNow, vectorKey, "wrong", nil)},
	} {
		_, _, read, err := verify(x.r, "sqs", body, vectorNow)
		if code(err) != x.code || read != x.read || x.code == "" && err != nil {
			t.Errorf("%s: %q (body read: %v) %v, want %q (%v)", x.what, code(err), read, err, x.code, x.read)
		}
	}
	_, _, _, err := verify(signed(body, vectorNow.Add(-time.Hour), vectorKey, vectorSecret, nil), "sqs", body, vectorNow)
	if err == nil || !strings.Contains(err.Error(), "2015-08-30T12:36:00Z") || !strings.Contains(err.Error(), "2015-08-30T11:36:00Z") {
		t.Errorf("the clock error should show both times: %v", err)
	}
	late := errors.New("the body did not arrive")
	if _, _, err := VerifySigV4(signed(body, vectorNow, vectorKey, vectorSecret, nil), "sqs", func() ([]byte, error) { return nil, late }, vectorNow, time.Minute, func(string) string { return vectorSecret }); !errors.Is(err, late) {
		t.Errorf("the body's own error should come back: %v", err)
	}
}
