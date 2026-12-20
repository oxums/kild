package challenge

import (
	"html"
	"io"
	"net/http"
	"strings"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/router"
	"github.com/lu2000luk/kild/core/router/edge"
)

// pageData is one page of the reserved path.
type pageData struct {
	Title, Message string
	Retry          string // a "Try again" link
	Home           bool   // a link to the site's front page
	// The challenge itself.
	Widget                   bool
	Checkbox                 bool // a visible checkbox; else the check starts by itself
	Nonce, Redirect          string
	Script, Endpoint, Action string
}

// The widget's look: Cap's CSS variables, in the router pages' dark palette.
const widgetCSS = `<style>
.gate{margin-top:clamp(20px,3vw,36px);min-height:72px;display:flex;flex-direction:column;align-items:flex-start;gap:12px}
.gate cap-widget{--cap-background:#18181b;--cap-border-color:#27272a;--cap-border-radius:14px;--cap-color:#f4f4f5;--cap-checkbox-border:1px solid #3f3f46;--cap-checkbox-background:#111112;--cap-spinner-color:{{accent}};--cap-spinner-background-color:#27272a;--cap-widget-height:58px;--cap-widget-width:300px;animation:pop .42s cubic-bezier(.34,1.56,.64,1)}
.gate a,.gate button{font:inherit;color:#111112;background:{{accent}};border:0;border-radius:999px;padding:.55em 1.1em;text-decoration:none;cursor:pointer;transition:transform .25s cubic-bezier(.34,1.56,.64,1)}
.gate a:active,.gate button:active{transform:scale(.96)}
.gate .err{color:#fca5a5;margin:0;min-height:1.45em}
noscript p{color:#fca5a5}
</style>`

// render writes a page in the router pages' look.
func (s *Service) render(w http.ResponseWriter, status int, d pageData) {
	var body strings.Builder
	body.WriteString(`<div class="gate">`)
	if d.Widget {
		body.WriteString(widgetCSS)
		body.WriteString(`<form id="g" method="post" action="` + html.EscapeString(d.Action) + `">` +
			`<input type="hidden" name="nonce" value="` + html.EscapeString(d.Nonce) + `">` +
			`<input type="hidden" name="rd" value="` + html.EscapeString(d.Redirect) + `">` +
			`<cap-widget id="w" data-cap-api-endpoint="` + html.EscapeString(d.Endpoint) + `" data-cap-hidden-field-name="cap-token"></cap-widget>` +
			`</form><p class="err" id="e" role="alert" aria-live="polite"></p>` +
			`<noscript><p>This check needs JavaScript. Turn it on for this site and reload.</p></noscript>` +
			`<script src="` + html.EscapeString(d.Script) + `" async></script>` +
			`<script>(()=>{const w=document.getElementById("w"),f=document.getElementById("g"),e=document.getElementById("e");` +
			`w.addEventListener("solve",x=>{let i=f.querySelector('input[name="cap-token"]');if(!i){i=document.createElement("input");i.type="hidden";i.name="cap-token";f.append(i)}i.value=x.detail.token;f.submit()});` +
			`w.addEventListener("error",x=>{e.textContent="The check could not run ("+((x.detail&&x.detail.message)||"no answer")+"). Reload the page to try again."});`)
		if !d.Checkbox {
			body.WriteString(`customElements.whenDefined("cap-widget").then(()=>setTimeout(()=>w.solve&&w.solve(),50));`)
		}
		body.WriteString(`})()</script>`)
	}
	if d.Retry != "" {
		body.WriteString(`<a href="` + html.EscapeString(d.Retry) + `">Try again</a>`)
	}
	if d.Home {
		body.WriteString(`<a href="/">Go to the front page</a>`)
	}
	body.WriteString(`</div>`)
	page := router.KildPage("challenge", d.Title, d.Message, body.String(), "Protected by Kild", "", edge.SetPagesAccent.Get(s.cfg, config.Instance))
	page = strings.Replace(page, " · </title>", "</title>", 1) // no service name on these pages
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, page)
}
