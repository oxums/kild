package telemetry

import (
	"net/url"
	"strings"
)

// secretParams are query parameters whose values are never stored: the
// OpenTelemetry semantic conventions' list for url.query (AWSAccessKeyId,
// Signature, sig, X-Goog-Signature) plus common credential names.
var secretParams = map[string]bool{"awsaccesskeyid": true, "signature": true, "sig": true, "x-goog-signature": true,
	"token": true, "access_token": true, "refresh_token": true, "id_token": true, "api_key": true, "apikey": true, "key": true,
	"secret": true, "client_secret": true, "password": true, "passwd": true, "auth": true, "code": true, "session": true}

// ScrubQuery is a raw query with the values of secretParams replaced by
// REDACTED; everything else is kept as sent. Function spans (url.query) and
// router access logs (@query) both store it this way.
func ScrubQuery(q string) string {
	parts := strings.Split(q, "&")
	for i, p := range parts {
		k, _, has := strings.Cut(p, "=")
		if name, err := url.QueryUnescape(k); has && err == nil && secretParams[strings.ToLower(name)] {
			parts[i] = k + "=REDACTED"
		}
	}
	return strings.Join(parts, "&")
}
