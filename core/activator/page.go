package activator

import (
	"context"
	"errors"
	"fmt"
	"html"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/dustin/go-humanize"

	"github.com/lu2000luk/kild/core/router"
)

// The page of a sleeping service (D373). A browser that opens one is held for
// deploy.sleep.page_after; then it gets the building page's design with the
// title "Starting", which says what the wake waits for and loads again every
// router.pages.deploying_retry seconds until the service answers. Render shows
// an interstitial too (https://render.com/docs/free), and a wait of ten seconds
// and more has to say what it waits for
// (https://www.nngroup.com/alertbox/response-times.html). Programs, assets,
// requests with a body and WebSockets are held as before.

// HeaderWake is how long an answer waited for the wake, or "waking" and
// "failed" on Kild's own pages.
const HeaderWake = "X-Kild-Wake"

// Steps of a wake.
const (
	StepMachine = "machine" // no machine can run it just now
	StepPull    = "pull"    // its image is not on the machine
	StepStart   = "start"
	StepHealth  = "health" // it runs and is not ready yet
)

// Status is how far a wake is.
type Status struct {
	Step                  string
	DoneBytes, TotalBytes uint64        // StepPull
	Began                 time.Time     // zero: nothing wakes it now
	Usual                 time.Duration // what its last wakes took; 0: not known
}

// PageKind is which page a browser gets.
type PageKind int

const (
	PageWaking PageKind = iota
	PageFailed
	PageNotSent // a form that waited in vain: it was not delivered
)

// Page is what a page says.
type Page struct {
	Kind PageKind
	Text string // a sentence for visitors
	Logs string // PageFailed: the deploy logs, for somebody with access
}

// KildPage is Kild's own page for p, with its placeholders. retry: a waking
// page loads again by itself.
func KildPage(p Page, retry bool) string {
	switch p.Kind {
	case PageFailed:
		return router.WakeFailedPage(html.EscapeString(p.Text), p.Logs)
	case PageNotSent:
		return router.NotSentPage()
	}
	return router.WakingPage(html.EscapeString(p.Text), retry)
}

// Failure is why a wake failed, with words for a visitor next to the owner's.
type Failure struct {
	Reason  string        // "machine", "pull", "crash"...
	Visitor string        // a sentence without settings, names or logs
	Again   time.Duration // until another try starts one
	Err     error
}

func (f *Failure) Error() string { return f.Err.Error() }
func (f *Failure) Unwrap() error { return f.Err }

// pageLoad reports a browser opening an address, not what a page then asks for.
// Kild's page asks for its own address with exactly "text/html"; htmx, Turbo and
// others that fetch HTML name more, and are held like every other request.
func pageLoad(r *http.Request) bool {
	return r.Method == http.MethodGet && r.ContentLength == 0 && len(r.TransferEncoding) == 0 &&
		(navigates(r) || r.Header.Get("Accept") == "text/html" && r.Header.Get("Sec-Fetch-Dest") == "empty" && router.IsBrowser(r.UserAgent(), "text/html") && r.Header.Get("Upgrade") == "")
}

// formPost reports a form sent by a browser as a page load.
func formPost(r *http.Request) bool { return r.Method == http.MethodPost && navigates(r) }

func navigates(r *http.Request) bool {
	for _, h := range []string{"Upgrade", "HX-Request", "Turbo-Frame", "X-Requested-With"} { // over plain HTTP these are all that tells a script's request
		if r.Header.Get(h) != "" {
			return false
		}
	}
	if !router.IsBrowser(r.UserAgent(), r.Header.Get("Accept")) {
		return false
	}
	switch r.Header.Get("Sec-Fetch-Dest") {
	case "", "document", "iframe", "frame": // "": an older browser, or an address without TLS
		return true
	}
	return false
}

func (a *Activator) status(k Key) Status {
	if a.o.Status == nil {
		return Status{}
	}
	return a.o.Status(k)
}

type woken struct {
	addr string
	took time.Duration
	err  error
}

// awaitPage is await for a page load. waits: the wake has run for longer than a
// page load is held, so its page is due. The wake goes on.
func (a *Activator) awaitPage(w http.ResponseWriter, r *http.Request, l *listener) (addr string, took time.Duration, waits bool, err error) {
	ctx := r.Context()
	var after time.Duration
	if a.o.PageAfter != nil {
		after = a.o.PageAfter(l.key)
	}
	if st := a.status(l.key); !st.Began.IsZero() {
		if after -= time.Since(st.Began); after <= 0 { // the page loading again
			if after = preferWait(r); after <= 0 || l.held.Load()*2 > a.maxHeld() { // half of the places stay for requests that have no page
				return "", 0, true, nil
			}
			ctx, cancel := context.WithTimeout(ctx, after) // the wake has its own: it goes on
			defer cancel()
			if addr, took, err = a.await(ctx, l); err != nil && ctx.Err() != nil {
				w.Header().Set("Preference-Applied", "wait") // it may ask again at once
				return "", 0, r.Context().Err() == nil, r.Context().Err()
			}
			return addr, took, err != nil && !a.status(l.key).Began.IsZero(), err
		}
	}
	done := make(chan woken, 1)
	go func() { // not with the request's context: the wake begins also when the page is due at once
		addr, took, err := a.await(context.WithoutCancel(ctx), l)
		done <- woken{addr, took, err}
	}()
	t := time.NewTimer(after)
	defer t.Stop()
	select {
	case got := <-done:
		return got.addr, got.took, got.err != nil && !a.status(l.key).Began.IsZero(), got.err
	case <-t.C:
		return "", 0, true, nil
	case <-ctx.Done():
		return "", 0, false, ctx.Err()
	}
}

// preferWait is how long Kild's page wants its request held while the wake goes on
// (RFC 7240, "wait"): it then gets the service the moment that is up.
func preferWait(r *http.Request) time.Duration {
	s, ok := strings.CutPrefix(r.Header.Get("Prefer"), "wait=")
	n, err := strconv.Atoi(s)
	if !ok || err != nil || n > 3600 {
		return 0
	}
	return time.Duration(n) * time.Second
}

// page answers with a page instead of the service; false: there is none.
func (a *Activator) page(l *listener, w http.ResponseWriter, r *http.Request, kind PageKind, err error) bool {
	p := Page{Kind: kind}
	f := (*Failure)(nil)
	if errors.As(err, &f) && f.Reason == "gone" && kind == PageFailed { // the next one takes over in a moment
		p.Kind, kind = PageWaking, PageWaking
	}
	state, again, planned := "waking", time.Duration(0), false
	if kind == PageWaking {
		if p.Text = waitText(a.o.Label(l.key), a.status(l.key)); f != nil {
			p.Text = f.Visitor
		}
	} else {
		state, p.Text = "failed", "Something went wrong while it was starting."
		if f != nil {
			p.Text, again, planned = f.Visitor, f.Again, f.Reason == "schedule"
		}
		if a.o.Link != nil {
			p.Logs = a.o.Link(r, l.key)
		}
		if p.Logs == "" && !planned {
			p.Text += " Its owner can open its deploy logs in Kild to see why."
		}
	}
	body, retry := a.o.Page(l.key, p)
	if body == "" {
		return false
	}
	retry = max(retry, int((again+time.Second-1)/time.Second))
	id := r.Header.Get("X-Request-Id")
	if id == "" {
		body = strings.ReplaceAll(body, " · request {{request_id}}", "")
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("Retry-After", strconv.Itoa(max(1, retry)))
	h.Set(HeaderWake, state)
	w.WriteHeader(http.StatusServiceUnavailable)
	_, _ = strings.NewReplacer("{{status}}", "503", "{{request_id}}", html.EscapeString(id)).WriteString(w, body)
	return true
}

// waitText is what the page says a wake waits for.
func waitText(name string, st Status) string {
	switch st.Step {
	case StepMachine:
		return "Waiting for a machine with room for " + name + "."
	case StepPull:
		if st.TotalBytes > 0 {
			return fmt.Sprintf("Pulling the image of %s: %s of %s.", name, humanize.Bytes(st.DoneBytes), humanize.Bytes(st.TotalBytes))
		}
		return "Pulling the image of " + name + "."
	}
	s := name + " was asleep after a while without traffic and is starting again."
	if st.Step == StepHealth {
		s = name + " was asleep. It runs again and gets ready to answer."
	}
	if st.Usual >= time.Second {
		s += fmt.Sprintf(" This usually takes about %s.", st.Usual.Round(time.Second))
	}
	return s
}
