package s3gw

import (
	"crypto/subtle"
	"errors"
	"net/http"
	"slices"
	"time"
)

// headerSignature is the signature a request with an Authorization header
// must carry, with the signing key and canonical request it comes from.
func headerSignature(r *http.Request, ah authHeader, secret, amzDate, payload string) (key []byte, canonical, sig string) {
	key = signingKey(secret, ah.cred.date, ah.cred.region, ah.cred.service)
	canonical = canonicalRequest(r.Method, r.URL.Path, canonicalQuery(r.URL.Query(), ""), ah.signed, requestHeader(r), payload)
	return key, canonical, signature(key, stringToSign(amzDate, ah.cred.scope(), canonical))
}

// SigError is why VerifySigV4 refused a request, with AWS's code for it.
type SigError struct{ Code, Msg string }

func (e *SigError) Error() string { return e.Msg }

// VerifySigV4 checks a request to another AWS-compatible service of Kild
// (the SQS front) signed with an Authorization header, over its whole body.
// secret returns an access key's secret, "" when there is no such key; body
// reads the request, only once the key is known, so a stranger cannot make
// Kild hold bodies.
func VerifySigV4(r *http.Request, service string, body func() ([]byte, error), now time.Time, skew time.Duration, secret func(accessKey string) string) (accessKey, region string, err error) {
	az := r.Header.Get("Authorization")
	if az == "" {
		return "", "", &SigError{"MissingAuthenticationToken", "the request has no Authorization header. Sign it with the access key pair from the resource's variables; an AWS SDK does so when AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY are set"}
	}
	ah, perr := parseAuthHeader(az, service)
	if perr == nil {
		perr = validSignedHeaders(ah.signed)
	}
	if perr == nil && r.Header.Get("X-Amz-Target") != "" && !slices.Contains(ah.signed, "x-amz-target") {
		perr = errors.New("the X-Amz-Target header, which names the action, is not signed")
	}
	if perr != nil {
		return "", "", &SigError{"IncompleteSignature", perr.Error() + ". Use an AWS SDK or the aws CLI to sign requests"}
	}
	amzDate := r.Header.Get("X-Amz-Date")
	t, terr := time.Parse(amzDateFormat, amzDate)
	if terr != nil || ah.cred.date != t.Format("20060102") {
		return "", "", &SigError{"IncompleteSignature", "the X-Amz-Date header is missing, not like 20060102T150405Z, or not the date of the Credential. Use an AWS SDK or the aws CLI to sign requests"}
	}
	if d := now.Sub(t); d > skew || d < -skew {
		return "", "", &SigError{"RequestTimeTooSkewed", "the request was signed at " + t.Format(time.RFC3339) + " but the server's time is " + now.UTC().Format(time.RFC3339) + ", more than " + skew.String() + " apart. Set the client's clock (sudo timedatectl set-ntp true), or the server's"}
	}
	s := secret(ah.cred.accessKey)
	if s == "" {
		return "", "", &SigError{"InvalidClientTokenId", "the access key " + ah.cred.accessKey + " is unknown or was revoked. Copy the current pair from the resource's settings, or redeploy the service so it gets it"}
	}
	b, err := body()
	if err != nil {
		return "", "", err
	}
	payload := sha256Hex(b)
	if v := r.Header.Get("X-Amz-Content-Sha256"); v != "" && v != payload && v != unsignedPayload {
		return "", "", &SigError{"SignatureDoesNotMatch", "the X-Amz-Content-Sha256 header is not the SHA-256 of the body: something between the client and Kild changed the body"}
	} else if v != "" {
		payload = v
	}
	if _, _, sig := headerSignature(r, ah, s, amzDate, payload); subtle.ConstantTimeCompare([]byte(sig), []byte(ah.signature)) != 1 {
		return "", "", &SigError{"SignatureDoesNotMatch", "the signature does not match. The secret access key is not the one of " + ah.cred.accessKey + ", or a proxy changed the Host header or the path after the request was signed"}
	}
	return ah.cred.accessKey, ah.cred.region, nil
}
