package checks

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"math"
	"net"
	"strconv"
	"strings"
	"time"
)

// runCert handshakes with the server name, verifies the chain itself (so
// each failure gets its own words) and is down when the leaf expires within
// the threshold. Value is the days left.
func runCert(ctx context.Context, s Spec, o Options, timeout time.Duration) Result {
	port := s.Port
	if port == 0 {
		port = 443
	}
	addr := net.JoinHostPort(s.Host, strconv.Itoa(port))
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	raw, err := Dialer(timeout, o.AllowLocal, o.hint()).DialContext(ctx, "tcp", addr)
	if err != nil {
		return Result{Value: -1, Reason: dialReason(err), Message: fmt.Sprintf("Connecting to %s failed: %v", addr, err)}
	}
	defer func() { _ = raw.Close() }()
	if dl, ok := ctx.Deadline(); ok {
		_ = raw.SetDeadline(dl)
	}
	name := s.Host
	if net.ParseIP(name) != nil {
		name = "" // no SNI for an address
	}
	//nolint:gosec // verification is done below, by hand, to name each failure
	conn := tls.Client(raw, &tls.Config{ServerName: name, InsecureSkipVerify: true, MinVersion: tls.VersionTLS10})
	if err := conn.HandshakeContext(ctx); err != nil {
		var rh tls.RecordHeaderError
		var ne net.Error
		switch {
		case errors.As(err, &rh) || strings.Contains(err.Error(), "does not look like a TLS handshake") || strings.Contains(err.Error(), "first record"):
			return Result{Value: -1, Reason: "not_tls", Message: fmt.Sprintf("%s does not speak TLS: the port answered with something else. Check the port (443 for HTTPS).", addr)}
		case errors.As(err, &ne) && ne.Timeout(), errors.Is(err, context.DeadlineExceeded):
			return Result{Value: -1, Reason: "timeout", Message: fmt.Sprintf("%s accepted the connection but no TLS handshake finished within %s. Check the port (443 for HTTPS).", addr, round(timeout))}
		}
		return Result{Value: -1, Reason: "not_tls", Message: fmt.Sprintf("The TLS handshake with %s failed: %v", addr, err)}
	}
	certs := conn.ConnectionState().PeerCertificates
	if len(certs) == 0 {
		return Result{Value: -1, Reason: "not_tls", Message: addr + " sent no certificate."}
	}
	return judge(certs, s, o)
}

// judge names what is wrong with a chain, in the order a person fixes it.
func judge(certs []*x509.Certificate, s Spec, o Options) Result {
	now := o.now()
	leaf := certs[0]
	days := leaf.NotAfter.Sub(now).Hours() / 24
	left := math.Floor(days)
	date := leaf.NotAfter.UTC().Format("2006-01-02")
	switch {
	case now.After(leaf.NotAfter):
		return Result{Value: left, Reason: "expired", Message: fmt.Sprintf("The certificate of %s expired on %s (%d days ago). Renew it.", s.Host, date, int(-left))}
	case now.Before(leaf.NotBefore):
		return Result{Value: left, Reason: "not_yet_valid", Message: fmt.Sprintf("The certificate of %s is not valid until %s. Check this machine's clock, or the issuer's.", s.Host, leaf.NotBefore.UTC().Format(time.RFC3339))}
	}
	if err := leaf.VerifyHostname(s.Host); err != nil {
		names := leaf.DNSNames
		for _, ip := range leaf.IPAddresses {
			names = append(names, ip.String())
		}
		if len(names) == 0 {
			names = []string{leaf.Subject.CommonName}
		}
		return Result{Value: left, Reason: "wrong_name", Message: fmt.Sprintf("The certificate of %s is for %s, not %s. Add the name to the certificate or check the host.", net.JoinHostPort(s.Host, strconv.Itoa(s.Port)), strings.Join(names, ", "), s.Host)}
	}
	inter := x509.NewCertPool()
	for _, c := range certs[1:] {
		inter.AddCert(c)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: o.Roots, Intermediates: inter, CurrentTime: now, DNSName: s.Host}); err != nil {
		if len(certs) == 1 && bytes.Equal(leaf.RawIssuer, leaf.RawSubject) && leaf.CheckSignature(leaf.SignatureAlgorithm, leaf.RawTBSCertificate, leaf.Signature) == nil {
			return Result{Value: left, Reason: "self_signed", Message: fmt.Sprintf("The certificate of %s is self-signed, so browsers do not trust it. Use one from a public CA (Kild's routers get Let's Encrypt certificates).", s.Host)}
		}
		var ua x509.UnknownAuthorityError
		if errors.As(err, &ua) {
			return Result{Value: left, Reason: "unknown_issuer", Message: fmt.Sprintf("The certificate of %s comes from an issuer this machine does not trust (%s). Send the full chain, intermediates included, or use a public CA.", s.Host, leaf.Issuer.CommonName)}
		}
		return Result{Value: left, Reason: "unknown_issuer", Message: fmt.Sprintf("The certificate chain of %s does not verify: %v", s.Host, err)}
	}
	if within := s.ExpiresWithinDays; within > 0 && days < float64(within) {
		return Result{Value: left, Reason: "expiring", Message: fmt.Sprintf("The certificate of %s expires on %s, in %d days (alert within %d). Renew it.", s.Host, date, int(left), within)}
	}
	return Result{Up: true, Value: left, Message: fmt.Sprintf("The certificate of %s is valid for %d more days (until %s), issued by %s.", s.Host, int(left), date, leaf.Issuer.CommonName)}
}
