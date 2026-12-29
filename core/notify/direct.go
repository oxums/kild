package notify

import (
	"context"
	"net/mail"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
)

// EmailConfigured reports whether mail can go out at all, so callers can
// choose between emailing and showing a link to copy: there is a server
// (notify.smtp.host) and a sender (notify.smtp.from).
func (s *Service) EmailConfigured() bool {
	_, err := s.sender()
	return err == nil && strings.TrimSpace(setSMTPHost.Get(s.cfg, config.Instance)) != ""
}

func (s *Service) sender() (*mail.Address, error) {
	return mail.ParseAddress(strings.TrimSpace(setSMTPFrom.Get(s.cfg, config.Instance)))
}

// SendEmail mails one notification to an address outside channel routing
// (an invite to someone without an account). Failures are *DeliveryError.
func (s *Service) SendEmail(ctx context.Context, to string, n Notification) error {
	if n.Time.IsZero() {
		n.Time = time.Now().UTC()
	}
	return s.sendMail(ctx, []string{to}, n, "")
}
