package notify

import (
	"context"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/config"
)

// EmailConfigured reports whether notify.smtp.host is set, so callers can
// choose between emailing and showing a link to copy.
func (s *Service) EmailConfigured() bool {
	return strings.TrimSpace(setSMTPHost.Get(s.cfg, config.Instance)) != ""
}

// SendEmail mails one notification to an address outside channel routing
// (an invite to someone without an account). Failures are *DeliveryError.
func (s *Service) SendEmail(ctx context.Context, to string, n Notification) error {
	if n.Time.IsZero() {
		n.Time = time.Now().UTC()
	}
	return s.sendMail(ctx, []string{to}, n, "")
}
