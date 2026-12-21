package notify

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"mime"
	"net"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/lu2000luk/kild/core/config"
)

var setSMTPSkipVerify = config.NewBool("notify.smtp.insecure_skip_verify", false,
	config.Desc("Skip SMTP certificate checks", "Accept any TLS certificate from the mail server (self-signed relays on a trusted network). Off: the certificate must be valid for notify.smtp.host."),
	config.IsDangerous(), config.IsAdvanced())

// SMTPTest sends a test email with the instance's SMTP settings (admins, from the settings page).
func (s *Service) SMTPTest(ctx context.Context, to string) ChannelTestResult {
	start := time.Now()
	n := Notification{Event: "notify.test", Severity: Info, Title: "Kild can send email",
		Body: "This test confirms the SMTP settings (notify.smtp.*) work. Notification emails will come from this address.",
		Link: "/notifications?tab=settings", Time: time.Now().UTC(),
		Fields: map[string]string{"Server": net.JoinHostPort(setSMTPHost.Get(s.cfg, config.Instance), strconv.Itoa(setSMTPPort.Get(s.cfg, config.Instance))), "Encryption": setSMTPTLS.Get(s.cfg, config.Instance)}}
	err := s.sendMail(ctx, []string{to}, n, "")
	res := ChannelTestResult{DurationMs: time.Since(start).Milliseconds()}
	if err == nil {
		res.OK, res.Message = true, "Sent to "+to+". Check its inbox (and the spam folder)."
		return res
	}
	var de *DeliveryError
	if errors.As(err, &de) {
		res.Message, res.Fix = de.What, de.Fix
		if de.Why != "" {
			res.Message += ": " + de.Why
		}
		return res
	}
	res.Message = err.Error()
	return res
}

// sendMail sends n as one email to every address in to.
func (s *Service) sendMail(ctx context.Context, to []string, n Notification, msgID string) error {
	cfg := s.cfg
	host := strings.TrimSpace(setSMTPHost.Get(cfg, config.Instance))
	port := setSMTPPort.Get(cfg, config.Instance)
	mode := setSMTPTLS.Get(cfg, config.Instance)
	if host == "" {
		return &DeliveryError{What: "email is not set up", Why: "notify.smtp.host is empty",
			Fix: "an admin sets notify.smtp.host, notify.smtp.port, notify.smtp.from (and username/password) in Settings, or `kild config set notify.smtp.host smtp.example.com`"}
	}
	fromRaw := strings.TrimSpace(setSMTPFrom.Get(cfg, config.Instance))
	from, err := mail.ParseAddress(fromRaw)
	if err != nil {
		return &DeliveryError{What: "the sender address is not set or not valid", Why: fmt.Sprintf("notify.smtp.from is %q", fromRaw),
			Fix: `set notify.smtp.from to an address the mail server lets you send as, e.g. "Kild <kild@example.com>"`}
	}
	if len(to) == 0 {
		return &DeliveryError{What: "no recipients", Fix: "add addresses to the channel", Permanent: true}
	}
	msg, err := s.buildMail(from, to, n, msgID)
	if err != nil {
		return &DeliveryError{What: "could not build the email", Why: err.Error(), Permanent: true}
	}

	timeout := setSMTPTimeout.Get(cfg, config.Instance)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	fail := func(stage string, err error) error { return smtpError(stage, host, port, mode, timeout, err) }

	d := net.Dialer{Timeout: timeout}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return fail("connect", err)
	}
	defer func() { _ = conn.Close() }()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl) // the whole conversation shares the timeout
	}
	tlsCfg := &tls.Config{ServerName: host, InsecureSkipVerify: setSMTPSkipVerify.Get(cfg, config.Instance), MinVersion: tls.VersionTLS12} //nolint:gosec // opt-in, dangerous setting
	if mode == "tls" {
		tc := tls.Client(conn, tlsCfg)
		if err := tc.HandshakeContext(ctx); err != nil {
			return fail("tls", err)
		}
		conn = tc
	}
	c, err := smtp.NewClient(conn, host)
	if err != nil {
		return fail("greeting", err)
	}
	defer func() { _ = c.Close() }()
	if err := c.Hello(s.heloName()); err != nil {
		return fail("hello", err)
	}
	if mode == "starttls" {
		if ok, _ := c.Extension("STARTTLS"); !ok {
			return &DeliveryError{What: "the mail server does not offer STARTTLS", Why: addr + " only speaks unencrypted SMTP",
				Fix: "use the provider's submission port with notify.smtp.port=587, or notify.smtp.tls=tls with port 465; notify.smtp.tls=none only for a relay on a trusted network"}
		}
		if err := c.StartTLS(tlsCfg); err != nil {
			return fail("tls", err)
		}
	}
	if user := setSMTPUser.Get(cfg, config.Instance); user != "" {
		if ok, _ := c.Extension("AUTH"); !ok {
			return &DeliveryError{What: "the mail server does not accept sign-in here", Why: addr + " offers no AUTH" + map[bool]string{true: " on an unencrypted connection", false: ""}[mode == "none"],
				Fix: "most servers allow sign-in only after encryption: set notify.smtp.tls=starttls (port 587) or tls (port 465); for an open relay clear notify.smtp.username"}
		}
		if err := c.Auth(smtp.PlainAuth("", user, setSMTPPassword.Reveal(cfg, config.Instance), host)); err != nil {
			return fail("auth", err)
		}
	}
	if err := c.Mail(from.Address); err != nil {
		return fail("mail", err)
	}
	for _, rcpt := range to {
		if err := c.Rcpt(rcpt); err != nil {
			return fail("rcpt "+rcpt, err)
		}
	}
	w, err := c.Data()
	if err != nil {
		return fail("data", err)
	}
	if _, err := w.Write(msg); err != nil {
		return fail("data", err)
	}
	if err := w.Close(); err != nil {
		return fail("data", err)
	}
	_ = c.Quit() // the message is accepted; a failed goodbye does not matter
	return nil
}

func (s *Service) heloName() string {
	if h := setSMTPHelo.Get(s.cfg, config.Instance); h != "" {
		return h
	}
	if u, err := url.Parse(DashboardURL(s.cfg)); err == nil && u.Hostname() != "" {
		return u.Hostname()
	}
	return "localhost"
}

// buildMail writes RFC 5322 headers (Date, Message-ID, List-Unsubscribe,
// Auto-Submitted) and the multipart/alternative body from Format.
func (s *Service) buildMail(from *mail.Address, to []string, n Notification, msgID string) ([]byte, error) {
	ctype, body, err := Format(s.cfg, TypeEmail, n)
	if err != nil {
		return nil, err
	}
	domainPart := from.Address[strings.LastIndexByte(from.Address, '@')+1:]
	if msgID == "" {
		msgID = strconv.FormatInt(time.Now().UnixNano(), 36)
	}
	subject := n.Title
	if n.Severity != Info {
		subject = "[" + severityLabel(n.Severity) + "] " + subject
	}
	if p := n.Fields["Project"]; p != "" {
		subject += " · " + p
	}
	var b bytes.Buffer
	h := func(k, v string) { b.WriteString(k + ": " + v + "\r\n") }
	h("From", from.String())
	h("To", strings.Join(to, ", "))
	h("Subject", mime.QEncoding.Encode("utf-8", subject))
	h("Date", time.Now().Format(time.RFC1123Z))
	h("Message-ID", "<"+msgID+"@"+domainPart+">")
	h("MIME-Version", "1.0")
	h("Content-Type", ctype)
	h("Auto-Submitted", "auto-generated") // RFC 3834: no vacation auto-replies
	h("X-Auto-Response-Suppress", "All")
	h("X-Kild-Event", n.Event)
	if n.Unsubscribe != "" { // RFC 8058 one-click: the receiver POSTs List-Unsubscribe=One-Click to the URL
		h("List-Unsubscribe", "<"+n.Unsubscribe+">")
		h("List-Unsubscribe-Post", "List-Unsubscribe=One-Click")
	} else if base := DashboardURL(s.cfg); base != "" {
		h("List-Unsubscribe", "<"+base+"/notifications?tab=settings>")
	}
	b.WriteString("\r\n")
	b.Write(body)
	return b.Bytes(), nil
}

// smtpError explains an SMTP failure at a stage: what happened, why, how to fix it.
func smtpError(stage, host string, port int, mode string, timeout time.Duration, err error) *DeliveryError {
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	e := &DeliveryError{What: "sending the email failed", Why: err.Error()}
	var dnsErr *net.DNSError
	var netErr net.Error
	var tpErr *textproto.Error
	var recErr tls.RecordHeaderError
	var certErr *tls.CertificateVerificationError
	var unknownCA x509.UnknownAuthorityError
	var hostErr x509.HostnameError
	switch {
	case errors.As(err, &dnsErr):
		e.What, e.Why, e.Fix = "the mail server's name was not found", host+" does not resolve", "check notify.smtp.host (and this server's DNS)"
	case errors.Is(err, syscall.ECONNREFUSED), isDialRefused(err):
		e.What, e.Why, e.Fix = "could not connect to the mail server", addr+" refused the connection", "check notify.smtp.host and notify.smtp.port (587 STARTTLS, 465 TLS, 25 plain relay)"
	case errors.As(err, &recErr) || strings.Contains(err.Error(), "first record does not look like a TLS handshake"):
		e.What, e.Why = "TLS mismatch", addr+" answered in plain text, but notify.smtp.tls is "+mode
		e.Fix = "set notify.smtp.tls=starttls for port 587 (or 25), or keep tls and use port 465"
	case errors.As(err, &certErr) || errors.As(err, &unknownCA) || errors.As(err, &hostErr):
		e.What, e.Fix = "the mail server's certificate is not trusted",
			"put the name on the certificate in notify.smtp.host, install the server's CA on this host, or (trusted networks only) turn on notify.smtp.insecure_skip_verify"
	case errors.As(err, &netErr) && netErr.Timeout(), errors.Is(err, context.DeadlineExceeded):
		e.What, e.Why = "the mail server did not answer", fmt.Sprintf("no reply from %s within notify.smtp.timeout (%s) while at %s", addr, timeout, stage)
		e.Fix = "check notify.smtp.host and notify.smtp.port and that outbound SMTP is not blocked by a firewall (many clouds block port 25)"
		if stage == "greeting" && mode != "tls" {
			e.Fix = "port " + strconv.Itoa(port) + " may expect TLS from the first byte (465 does): set notify.smtp.tls=tls; otherwise " + e.Fix
		}
	case strings.Contains(err.Error(), "unencrypted connection"):
		e.What, e.Why, e.Fix = "the password was not sent", "the connection is not encrypted and Kild never sends a password in clear",
			"set notify.smtp.tls=starttls (port 587) or tls (port 465)"
	case errors.As(err, &tpErr):
		e.Why = fmt.Sprintf("the server said %d %s", tpErr.Code, tpErr.Msg)
		switch {
		case stage == "auth" && (tpErr.Code == 535 || tpErr.Code == 534 || tpErr.Code == 454 || tpErr.Code == 530):
			e.What, e.Fix = "the mail server refused the sign-in", "check notify.smtp.username and notify.smtp.password (many providers want an app password or API key)"
		case stage == "mail" && tpErr.Code == 530:
			e.What, e.Fix = "the mail server wants a sign-in", "set notify.smtp.username and notify.smtp.password"
		case stage == "mail":
			e.What, e.Fix = "the mail server refused the sender", "set notify.smtp.from to an address this account may send as (verify the domain with your provider)"
		case strings.HasPrefix(stage, "rcpt"):
			e.What = "the mail server refused the recipient " + strings.TrimPrefix(stage, "rcpt ")
			e.Fix = "check the address in the channel"
			e.Permanent = tpErr.Code >= 500
			if tpErr.Code == 554 || tpErr.Code == 550 && strings.Contains(strings.ToLower(tpErr.Msg), "relay") {
				e.Fix = "the server does not relay for you: sign in (notify.smtp.username/password) or allow this host on the relay"
				e.Permanent = false
			}
		default:
			e.What, e.Fix = "the mail server refused the email at "+stage, "read the server's answer above; check the notify.smtp.* settings"
		}
	}
	return e
}

// isDialRefused catches connection failures syscall.ECONNREFUSED misses (Windows reports WSAECONNREFUSED).
func isDialRefused(err error) bool {
	var op *net.OpError
	var ne net.Error
	return errors.As(err, &op) && op.Op == "dial" && (!errors.As(err, &ne) || !ne.Timeout()) && strings.Contains(strings.ToLower(err.Error()), "refused")
}
