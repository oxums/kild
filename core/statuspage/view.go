package statuspage

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"html/template"
	"io"
	"math"
	"net/url"
	"sort"
	"strings"
	"time"
)

// The public page (D188). Server-rendered, readable without JavaScript, no
// third-party requests; the inline script only formats times, refreshes the
// blocks that changed (by data-rev) and draws the bar tooltip. Every inline
// block is allowed by its hash in the Content-Security-Policy, so the cached
// bytes need no per-request nonce.

//go:embed page.css
var pageCSS string

//go:embed page.js
var pageJS string

//go:embed CalSans-SemiBold.woff2
var calSans []byte

// Font is the headline font (Cal Sans SemiBold, SIL OFL 1.1, see
// CalSans-OFL.txt), served by the page itself so it needs no sign-in.
func Font() []byte { return calSans }

// FontVersion is a content hash for the font URL, so it can be cached forever.
var FontVersion = func() string { s := sha256.Sum256(calSans); return hex.EncodeToString(s[:4]) }()

// Options are the page's settings (statuspage.page.*).
type Options struct {
	Path, Lang, Description, LogoURL, HomeURL, HomeLabel string
	Accent, Theme, Motion, Uptime, CollapseGroups        string
	MaxWidth, Refresh, HistoryDays, UptimeDays           int
	Weight                                               float64 // statuspage.uptime.partial_weight, for the tooltip's day uptime
	PoweredBy, Indexable                                 bool
	Zone                                                 *time.Location
	Stale                                                time.Time // non-zero: this is the last good page, served because a rebuild failed
	// FeedURL and JSONURL: the Atom and JSON addresses (default: Path?format=…).
	FeedURL, JSONURL string
	// SubscribeURL is where the Subscribe form posts (D284); empty: no form.
	// SubEmail and SubWebhook say which kinds it offers.
	SubscribeURL         string
	SubEmail, SubWebhook bool
	// CopyStale, for a published copy (D286): after this many seconds the
	// copy says it may be out of date. 0: a live page.
	CopyStale int
	Now       time.Time
}

// Rendered is one rendering with what its headers need.
type Rendered struct {
	HTML []byte
	ETag string // weak, over the content without the "checked" time
	CSP  string // script and style hashes of this rendering
}

// Render draws the page.
func Render(p *Page, o Options) (*Rendered, error) {
	v := view(p, o)
	var buf bytes.Buffer
	if err := page.Execute(&buf, v); err != nil {
		return nil, err
	}
	html := buf.Bytes()
	sum := sha256.Sum256(bytes.ReplaceAll(bytes.ReplaceAll(html, []byte(v.UpdatedISO), nil), []byte(v.UpdatedTxt), nil))
	csp := "default-src 'none'; style-src " + hashSrc(pageCSS, string(v.VarsCSS)) + "; script-src " + hashSrc(pageJS) +
		"; img-src 'self' data: https:; font-src 'self'; connect-src 'self'; base-uri 'none'; form-action " + formAction(o.SubscribeURL)
	return &Rendered{HTML: html, ETag: `W/"` + hex.EncodeToString(sum[:8]) + `"`, CSP: csp}, nil
}

// formAction allows the Subscribe form's target only: this origin, or the
// instance's when a published copy posts back to it.
func formAction(target string) string {
	if target == "" {
		return "'none'"
	}
	if u, err := url.Parse(target); err == nil && u.Host != "" && (u.Scheme == "https" || u.Scheme == "http") {
		return u.Scheme + "://" + u.Host
	}
	return "'self'"
}

func hashSrc(blocks ...string) string {
	out := make([]string, len(blocks))
	for i, b := range blocks {
		s := sha256.Sum256([]byte(b))
		out[i] = "'sha256-" + base64.StdEncoding.EncodeToString(s[:]) + "'"
	}
	return strings.Join(out, " ")
}

// RenderUnavailable is the page shown when there is no good page to fall back on.
func RenderUnavailable(w io.Writer, title string, retry int) error {
	return unavailable.Execute(w, struct {
		Title   string
		Retry   int
		CSS     template.CSS
		CSSHash string
	}{title, retry, template.CSS(pageCSS), hashSrc(pageCSS)})
}

// UnavailableCSP allows the unavailable page's one style block.
func UnavailableCSP() string {
	return "default-src 'none'; style-src " + hashSrc(pageCSS) + "; base-uri 'none'; form-action 'none'"
}

// ---- view model ----

type pageView struct {
	Opt                    Options
	Title, Summary, Sub    string
	Overall                Health
	BannerHref, BannerRev  string
	UpdatedISO, UpdatedTxt string
	ZoneName               string
	Favicon                template.URL
	VarsCSS                template.CSS
	CSS                    template.CSS
	JS                     template.JS
	FontURL                string
	SubForm                bool
	Active, Upcoming       []incView
	UpcomingRev            string
	Groups                 []groupView
	GroupsRev              string
	Past                   []pastDay
	PastRev                string
	Bars                   bool
	Percent                bool
	Windows                []int // bar windows shown by width: e.g. 90, 60, 30
	StaleTxt               string
	Lang                   string
}

type groupView struct {
	ID, Name, Rev string
	Open          bool
	Worst         Health
	Rollup        string
	Items         []itemView
}

type itemView struct {
	Key, Name, Kind, Rev string
	Health               Health
	Bars                 []barView
	Start                string
	Percents             []pctView // one per window, widest first
	Aria                 string
}

type pctView struct {
	Window int
	Text   string // "99.98%" or "No data yet"
	Title  string
}

type barView struct {
	Code byte
	Data string // "deg,part,maj,mnt,pau,obs" seconds, disrupted days only
}

type incView struct {
	ID, Title, Impact, ImpactLabel, Status, StatusLabel, Rev string
	CreatedTxt, AgoTxt                                       string
	Created, Resolved                                        time.Time
	IsResolved, IsMaint                                      bool
	Window                                                   string // maintenance: "Dec 22, 02:00 to 03:00"
	EndsISO, EndsTxt                                         string
	NextISO, NextTxt                                         string // a promise still in the future
	Affected                                                 []chip
	Starts                                                   time.Time
	Took                                                     string
	Updates                                                  []updView
	From, To                                                 string // ISO, for the tooltip's overlap
}

type updView struct {
	At                time.Time
	AtTxt             string
	Status, Label     string
	Body              template.HTML // escaped, URLs linked
	Newest, Resolving bool
}

type pastDay struct {
	Date      time.Time
	Incidents []incView
}

func view(p *Page, o Options) pageView {
	if o.Now.IsZero() {
		o.Now = time.Now()
	}
	if o.Zone == nil {
		o.Zone = time.UTC
	}
	v := pageView{Opt: o, Title: p.Title, Overall: p.Overall, Summary: p.Summary, UpdatedISO: p.UpdatedAt.UTC().Format(time.RFC3339),
		UpdatedTxt: p.UpdatedAt.In(o.Zone).Format("Jan 2, 15:04 MST"), ZoneName: o.Zone.String(), CSS: template.CSS(pageCSS), JS: template.JS(pageJS),
		FontURL: strings.TrimRight(o.Path, "/") + "/cal-sans.woff2?v=" + FontVersion, Lang: o.Lang,
		Bars: o.Uptime != "off", Percent: o.Uptime == "bars_percent"}
	if v.Opt.FeedURL == "" {
		v.Opt.FeedURL = o.Path + "?format=atom"
	}
	if v.Opt.JSONURL == "" {
		v.Opt.JSONURL = o.Path + "?format=json"
	}
	v.SubForm = o.SubscribeURL != "" && (o.SubEmail || o.SubWebhook)
	if v.Lang == "" {
		v.Lang = "en"
	}
	if len(p.Items) == 0 && p.Overall == Operational {
		v.Summary, v.Sub = "No services listed yet", "This page is on, but nothing has been chosen to show."
	} else {
		v.Sub = subLine(p)
	}
	for _, w := range []int{90, 60, 30} {
		if w <= o.UptimeDays || len(v.Windows) == 0 && w == 30 {
			v.Windows = append(v.Windows, min(w, o.UptimeDays))
		}
	}
	v.VarsCSS = template.CSS(fmt.Sprintf(`@font-face{font-family:"Cal Sans";src:url("%s") format("woff2");font-weight:600;font-display:swap}:root{--accent-l:%s;--maxw:%dpx}`,
		safePath(v.FontURL), safeColor(o.Accent), max(o.MaxWidth, 480)))
	v.Favicon = template.URL("data:image/svg+xml," + strings.ReplaceAll(fmt.Sprintf(
		"<svg xmlns='http://www.w3.org/2000/svg' viewBox='0 0 16 16'><circle cx='8' cy='8' r='7' fill='%s'/></svg>", faviconColor[p.Overall]), "#", "%23"))
	if !o.Stale.IsZero() {
		v.StaleTxt = "Showing the status from " + o.Stale.In(o.Zone).Format("15:04 MST") + ". Kild could not read its current state and retries by itself."
	}

	cutoff := o.Now.AddDate(0, 0, -o.HistoryDays)
	names := map[string]string{}
	for _, it := range p.Items {
		names[it.Key] = it.Name
	}
	var past []incView
	var newest *Incident
	for i, in := range p.Incidents {
		iv := incidentView(in, o.Zone, o.Now, names)
		switch {
		case in.Closed():
			if o.HistoryDays > 0 && in.ResolvedAt != nil && in.ResolvedAt.After(cutoff) {
				past = append(past, iv)
			}
		case in.Kind == KindMaintenance && in.Status == Scheduled:
			v.Upcoming = append(v.Upcoming, iv)
		default:
			v.Active = append(v.Active, iv)
			if in.Kind != KindMaintenance && (newest == nil || latest(in).After(latest(*newest))) {
				newest = &p.Incidents[i]
			}
		}
	}
	sort.SliceStable(v.Upcoming, func(i, j int) bool { return v.Upcoming[i].Starts.Before(v.Upcoming[j].Starts) })
	if newest != nil {
		v.BannerHref = "#inc-" + newest.ID
		v.Sub = newest.Title + " · updated " + ago(o.Now.Sub(latest(*newest)))
	}
	var urevs []string
	for _, u := range v.Upcoming {
		urevs = append(urevs, u.Rev)
	}
	v.UpcomingRev = rev(urevs...)
	sort.SliceStable(past, func(i, j int) bool { return past[i].Resolved.After(past[j].Resolved) })
	for _, iv := range past {
		day := time.Date(iv.Resolved.In(o.Zone).Year(), iv.Resolved.In(o.Zone).Month(), iv.Resolved.In(o.Zone).Day(), 0, 0, 0, 0, o.Zone)
		if n := len(v.Past); n > 0 && v.Past[n-1].Date.Equal(day) {
			v.Past[n-1].Incidents = append(v.Past[n-1].Incidents, iv)
		} else {
			v.Past = append(v.Past, pastDay{Date: day, Incidents: []incView{iv}})
		}
	}

	var revs []string
	for i, g := range p.Groups() {
		gv := groupView{ID: fmt.Sprintf("g-%d", i), Name: g.Name, Worst: Operational}
		up := 0
		var keys []string
		for _, it := range g.Items {
			iv := itemViewOf(it, o, v.Windows)
			gv.Items = append(gv.Items, iv)
			keys = append(keys, iv.Key+iv.Rev)
			if rank[it.Health] > rank[gv.Worst] {
				gv.Worst = it.Health
			}
			if rank[it.Health] == 0 {
				up++
			}
		}
		gv.Rollup = fmt.Sprintf("%d of %d operational", up, len(g.Items))
		if gv.Worst != Operational {
			gv.Rollup = Label(gv.Worst)
		}
		calm := gv.Worst == Operational
		collapse := o.CollapseGroups == "operational" || o.CollapseGroups == "platform" && g.Name == "Platform"
		gv.Open = !calm || !collapse
		gv.Rev = rev(gv.Name, gv.Rollup, fmt.Sprint(gv.Open), strings.Join(keys, ","))
		revs = append(revs, gv.Rev)
		v.Groups = append(v.Groups, gv)
	}
	v.GroupsRev = rev(revs...)
	v.BannerRev = rev(string(v.Overall), v.Summary, v.Sub, v.BannerHref)
	var prevs []string
	for _, d := range v.Past {
		for _, in := range d.Incidents {
			prevs = append(prevs, in.Rev)
		}
	}
	v.PastRev = rev(prevs...)
	return v
}

func itemViewOf(it Item, o Options, windows []int) itemView {
	iv := itemView{Key: it.Key, Name: it.Name, Kind: it.Kind, Health: it.Health}
	var dis []string
	if it.History != nil {
		iv.Start = it.History.Start
		details := map[string]DayDetail{}
		for _, d := range it.History.Disruptions {
			details[d.Date] = d
		}
		start, _ := time.Parse(time.DateOnly, it.History.Start)
		for i := 0; i < len(it.History.Days); i++ {
			b := barView{Code: it.History.Days[i]}
			if d, ok := details[start.AddDate(0, 0, i).Format(time.DateOnly)]; ok {
				b.Data = fmt.Sprintf("%d,%d,%d,%d,%d,%d", d.DegradedSeconds, d.PartialSeconds, d.MajorSeconds, d.MaintenanceSeconds, d.PausedSeconds, d.ObservedSeconds)
				if b.Code != CodeOK && b.Code != CodeNone {
					dis = append(dis, start.AddDate(0, 0, i).Format("Jan 2")+", "+codeWord[b.Code])
				}
			}
			iv.Bars = append(iv.Bars, b)
		}
	}
	if it.Uptime != nil {
		for _, w := range windows {
			pv := pctView{Window: w, Text: "No data yet", Title: "No data recorded. Tracking started recently."}
			if pc := it.Uptime.percent(w); pc != nil {
				pv.Text, pv.Title = pctText(*pc), fmt.Sprintf("%s uptime over the last %d days", pctText(*pc), w)
			}
			iv.Percents = append(iv.Percents, pv)
		}
	}
	aria := fmt.Sprintf("%s uptime, last %d days", it.Name, o.UptimeDays)
	if len(iv.Percents) > 0 {
		aria += ": " + iv.Percents[0].Text
	}
	if n := len(dis); n > 0 {
		shown := dis[max(0, n-5):]
		aria += fmt.Sprintf(". %d days with disruption: %s", n, strings.Join(shown, "; "))
		if n > 5 {
			aria += fmt.Sprintf(" and %d more", n-5)
		}
	}
	iv.Aria = aria + "."
	var bars strings.Builder
	for _, b := range iv.Bars {
		bars.WriteByte(b.Code)
		bars.WriteString(b.Data)
	}
	iv.Rev = rev(iv.Name, string(iv.Health), bars.String(), fmt.Sprint(iv.Percents))
	return iv
}

var codeWord = map[byte]string{CodeDegraded: "minor disruption", CodePartial: "partial outage", CodeMajor: "major outage", CodePaused: "paused"}

var faviconColor = map[Health]string{Operational: "#2a9461", Degraded: "#b47c00", PartialOutage: "#e0650f", MajorOutage: "#dc3b42", Maintenance: "#3b82e6", Paused: "#7c6bd6"}

func pctText(p float64) string {
	if p == 100 {
		return "100%"
	}
	return fmt.Sprintf("%.2f%%", math.Floor(p*100)/100)
}

func subLine(p *Page) string {
	var down, deg, paused int
	for _, it := range p.Items {
		switch it.Health {
		case PartialOutage, MajorOutage:
			down++
		case Degraded:
			deg++
		case Paused:
			paused++
		}
	}
	n := len(p.Items)
	are := func(k int) string {
		if k == 1 {
			return "is"
		}
		return "are"
	}
	switch {
	case down > 0:
		return fmt.Sprintf("%d of %d services %s down.", down, n, are(down))
	case deg > 0:
		return fmt.Sprintf("%d of %d services %s degraded.", deg, n, are(deg))
	case p.Overall == Maintenance:
		return "Some services are in scheduled maintenance."
	case paused > 0:
		return fmt.Sprintf("Everything is running normally. %d paused on purpose.", paused)
	case p.Overall != Operational:
		return "We are looking into it. Details below."
	}
	return "Everything is running normally."
}

type chip struct{ Key, Name string }

func incidentView(in Incident, loc *time.Location, now time.Time, names map[string]string) incView {
	iv := incView{ID: in.ID, Title: in.Title, Impact: in.Impact, ImpactLabel: capitalize(in.Impact), Status: in.Status, StatusLabel: statusWord(in.Status),
		Created: in.CreatedAt, IsResolved: in.Status == Resolved, From: in.CreatedAt.UTC().Format(time.RFC3339),
		CreatedTxt: in.CreatedAt.In(loc).Format("Jan 2, 15:04 MST"), AgoTxt: ago(now.Sub(in.CreatedAt)), IsMaint: in.Kind == KindMaintenance}
	if in.Closed() {
		iv.IsResolved = true
	}
	for _, k := range in.Affected {
		if n, ok := names[k]; ok {
			iv.Affected = append(iv.Affected, chip{k, n})
		}
	}
	if in.NextUpdateAt != nil && in.NextUpdateAt.After(now) && !in.Closed() {
		iv.NextISO, iv.NextTxt = in.NextUpdateAt.UTC().Format(time.RFC3339), in.NextUpdateAt.In(loc).Format("15:04 MST")
	}
	if iv.IsMaint && in.StartsAt != nil && in.EndsAt != nil {
		a, b := in.StartsAt.In(loc), in.EndsAt.In(loc)
		iv.Starts = *in.StartsAt
		iv.Window = a.Format("Jan 2, 15:04") + " to " + b.Format("15:04 MST")
		if a.YearDay() != b.YearDay() {
			iv.Window = a.Format("Jan 2, 15:04") + " to " + b.Format("Jan 2, 15:04 MST")
		}
		iv.EndsISO, iv.EndsTxt = in.EndsAt.UTC().Format(time.RFC3339), b.Format("15:04 MST")
		iv.From = in.StartsAt.UTC().Format(time.RFC3339)
		if in.ResolvedAt == nil {
			iv.To = iv.EndsISO
		}
	}
	if in.ResolvedAt != nil {
		iv.Resolved = *in.ResolvedAt
		iv.To = in.ResolvedAt.UTC().Format(time.RFC3339)
		iv.Took = "resolved after " + span(in.ResolvedAt.Sub(in.CreatedAt))
		if in.Kind == KindMaintenance {
			iv.Took = "maintenance, completed"
		}
	}
	var parts []string
	for i, u := range in.Updates {
		iv.Updates = append(iv.Updates, updView{At: u.At, AtTxt: u.At.In(loc).Format("Jan 2, 15:04 MST"), Status: u.Status, Label: statusWord(u.Status), Body: linkify(u.Body), Newest: i == 0, Resolving: i == 0 && u.Status == Resolved})
		parts = append(parts, u.At.String()+u.Status+u.Body)
	}
	iv.Rev = rev(append(parts, in.Title, in.Impact, in.Status, iv.NextISO, iv.Window, fmt.Sprint(iv.Affected))...)
	return iv
}

func latest(in Incident) time.Time {
	if len(in.Updates) > 0 {
		return in.Updates[0].At
	}
	return in.CreatedAt
}

func statusWord(s string) string { return capitalize(strings.ReplaceAll(s, "_", " ")) }

func capitalize(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// span is a duration in words: "1 h 12 min", "38 min", "3 d 2 h".
func span(d time.Duration) string {
	m := int(d.Round(time.Minute) / time.Minute)
	switch {
	case m < 1:
		return "under a minute"
	case m < 60:
		return fmt.Sprintf("%d min", m)
	case m < 24*60:
		if m%60 == 0 {
			return fmt.Sprintf("%d h", m/60)
		}
		return fmt.Sprintf("%d h %d min", m/60, m%60)
	}
	if h := m / 60 % 24; h > 0 {
		return fmt.Sprintf("%d d %d h", m/1440, h)
	}
	return fmt.Sprintf("%d d", m/1440)
}

func ago(d time.Duration) string {
	if d < time.Minute {
		return "just now"
	}
	return span(d) + " ago"
}

// rev is a short hash of a block's inputs: the script replaces a block only when it changed.
func rev(parts ...string) string {
	s := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(s[:5])
}

// safeColor keeps a colour setting to #hex, so it cannot break out of the style block.
func safeColor(c string) string {
	c = strings.TrimSpace(c)
	if len(c) == 7 && c[0] == '#' {
		if _, err := hex.DecodeString(c[1:]); err == nil {
			return c
		}
	}
	return "#2f6fd6"
}

// safePath keeps a URL path to characters that cannot leave a CSS string.
func safePath(p string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("/-_.?=", r) {
			return r
		}
		return -1
	}, p)
}

// linkify escapes text and links http(s) URLs in it; never HTML from the author.
func linkify(s string) template.HTML {
	var b strings.Builder
	for len(s) > 0 {
		i := strings.Index(s, "http://")
		if j := strings.Index(s, "https://"); j >= 0 && (i < 0 || j < i) {
			i = j
		}
		if i < 0 {
			b.WriteString(template.HTMLEscapeString(s))
			break
		}
		b.WriteString(template.HTMLEscapeString(s[:i]))
		end := strings.IndexAny(s[i:], " \n\t\r<>\"")
		if end < 0 {
			end = len(s) - i
		}
		u := strings.TrimRight(s[i:i+end], ".,;:!?)")
		esc := template.HTMLEscapeString(u)
		b.WriteString(`<a href="` + esc + `" rel="nofollow noopener noreferrer" target="_blank">` + esc + `</a>`)
		s = s[i+len(u):]
	}
	return template.HTML(b.String())
}

var funcs = template.FuncMap{
	"label": Label,
	"code":  func(b byte) string { return string(b) },
	"iso":   func(t time.Time) string { return t.UTC().Format(time.RFC3339) },
	"inzone": func(t time.Time, loc *time.Location) string {
		return t.In(loc).Format("Jan 2, 15:04")
	},
	"day":     func(t time.Time) string { return t.Format("Mon, Jan 2") },
	"dayISO":  func(t time.Time) string { return t.Format(time.DateOnly) },
	"older":   func(ups []updView) []updView { return ups[min(3, len(ups)):] },
	"recent":  func(ups []updView) []updView { return ups[:min(3, len(ups))] },
	"icon":    func(h Health) string { return icons[h] },
	"impIcon": func(impact string) string { return icons[impactHealth[impact]] },
	"health":  func(impact string) Health { return impactHealth[impact] },
	"plural": func(n int, one, many string) string {
		if n == 1 {
			return one
		}
		return many
	},
	"headline": Headline,
}

var icons = map[Health]string{Operational: "i-ok", Degraded: "i-deg", PartialOutage: "i-part", MajorOutage: "i-maj", Maintenance: "i-mnt", Paused: "i-pau"}

var impactHealth = map[string]Health{"none": Operational, "minor": Degraded, "major": PartialOutage, "critical": MajorOutage}
