package kit

import (
	"fmt"
	"strconv"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"

	chatv1 "github.com/lu2000luk/kild/gen/kild/chat/v1"
)

// Cut is appended where text was cut.
const Cut = "…"

// Clip cuts s to at most n characters (runes), ending in Cut when it cut.
func Clip(s string, n int) string {
	if n <= 0 || utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:max(n-1, 0)]) + Cut
}

// Fit returns m cut to what the platform shows: the text to max_text (the
// core already cut it with a link to the full view; this is the last
// guard), fields to max_fields, buttons to max_buttons, and buttons whose
// action id is too long dropped (they could never come back whole).
func Fit(c *chatv1.Capabilities, m *chatv1.Message) *chatv1.Message {
	out := proto.Clone(m).(*chatv1.Message)
	out.Text = Clip(out.Text, int(c.GetMaxText()))
	if n := int(c.GetMaxFields()); n > 0 && len(out.Fields) > n {
		out.Fields = out.Fields[:n]
	}
	var buttons []*chatv1.Button
	for _, b := range out.Buttons {
		if n := int(c.GetMaxActionId()); n > 0 && len(b.ActionId) > n {
			continue
		}
		buttons = append(buttons, b)
	}
	if n := int(c.GetMaxButtons()); n > 0 && len(buttons) > n {
		buttons = buttons[:n]
	}
	out.Buttons = buttons
	return out
}

// Fresh checks a signed request's timestamp (Unix seconds) against now and
// the window. The error names the clock, since a skewed server clock is the
// usual cause when every request fails (edge case 18).
func Fresh(ts string, nowMs, windowMs int64) error {
	sec, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return fmt.Errorf("the timestamp header %q is not a number", ts)
	}
	if windowMs <= 0 {
		windowMs = 5 * 60 * 1000
	}
	d := nowMs - sec*1000
	if d < 0 {
		d = -d
	}
	if d > windowMs {
		return fmt.Errorf("the request was signed %s away from this server's clock (more than the %s window, chat.signature.window): a replay, or this server's clock is wrong; check it with timedatectl and turn on NTP (timedatectl set-ntp true)",
			time.Duration(d)*time.Millisecond, time.Duration(windowMs)*time.Millisecond)
	}
	return nil
}

// Refuse is the answer to a request whose signature or timestamp failed:
// 401, nothing parsed, why kept for the core's log and counter.
func Refuse(why string) *chatv1.IngestResponse {
	return &chatv1.IngestResponse{Status: 401, ContentType: "application/json", Body: []byte(`{"error":"invalid request signature"}`), Refused: why}
}

// JSON is a 200 answer with a JSON body.
func JSON(body []byte) *chatv1.IngestResponse {
	return &chatv1.IngestResponse{Status: 200, ContentType: "application/json", Body: body}
}

// Bad is a 400 answer to a signed request Kild cannot read.
func Bad(why string) *chatv1.IngestResponse {
	return &chatv1.IngestResponse{Status: 400, ContentType: "text/plain; charset=utf-8", Body: []byte(why)}
}
