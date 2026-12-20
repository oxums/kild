package slack

import "net/http"

// SetTransport makes instances built from now on send through t (an
// emulator's TLS client); the returned func restores the default.
func SetTransport(t http.RoundTripper) func() {
	old := transport
	transport = t
	return func() { transport = old }
}
