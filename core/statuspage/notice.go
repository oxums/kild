package statuspage

import (
	"embed"
	"html/template"
	"io"
)

// The small pages the subscription links show (D284): the answer to the
// form, the confirmation and unsubscribe buttons. A link opened by a mail
// scanner only shows a button; the POST does the work.

//go:embed notice.html
var noticeFS embed.FS

var notice = template.Must(template.New("notice.html").ParseFS(noticeFS, "notice.html"))

// Notice is one such page.
type Notice struct {
	Title     string // the page's title
	Head, Sub string // what happened, and what to do now
	Tone      string // operational, degraded, major_outage: the banner colour
	Action    string // a form posting t=Token to this, with Button
	Token     string
	Button    string
	Secret    string // a webhook's signing secret, shown once
	Back      string // the status page
}

// RenderNotice draws a notice page.
func RenderNotice(w io.Writer, n Notice) error {
	if n.Tone == "" {
		n.Tone = "operational"
	}
	return notice.Execute(w, struct {
		Notice
		CSS template.CSS
	}{n, template.CSS(pageCSS + noticeCSS)})
}

const noticeCSS = `.notice-f{margin-top:12px;padding:16px;display:flex;flex-direction:column;gap:8px}.notice-f .copy{align-self:flex-start;min-width:120px;height:36px}.quiet a{color:var(--accent)}`

// NoticeCSP allows the notice page's style block and its own form.
func NoticeCSP() string {
	return "default-src 'none'; style-src " + hashSrc(pageCSS+noticeCSS) + "; base-uri 'none'; form-action 'self'; frame-ancestors 'none'"
}
