package statuspage

// Publishing a static copy of the page (D218, D286), like Upptime's static
// status page: the same one-document page rendered as files and deployed to
// a static site resource (D208), so it has the site's domains, certificate
// and access policy, and keeps answering while this server is down.
//
// Order: every file but the index first, the index last, then one atomic
// switch (static's pointer swap). A publish cut anywhere before the switch
// leaves the old copy serving whole. A copy is made on every change
// (debounced) and on a timer, so the time it shows stays recent; repeated
// failures are retried with backoff and alert once.

import (
	"context"
	"errors"
	"sort"
	"sync"
	"time"
)

// File is one file of the copy.
type File struct {
	Path string // "index.html", "cal-sans.woff2"
	Data []byte
}

// Target is where a copy goes. Put stores one file (content-addressed, not
// served yet); Switch makes the listed files the live copy at once.
type Target interface {
	Put(ctx context.Context, f File) (hash string, err error)
	Switch(ctx context.Context, files map[string]string, sizes map[string]int64) error
}

// IndexFile is the copy's entry document.
const IndexFile = "index.html"

// PublishState is what the settings show about the copy.
type PublishState struct {
	LastSuccess time.Time `json:"lastSuccess,omitzero" doc:"When the live copy was made."`
	LastAttempt time.Time `json:"lastAttempt,omitzero"`
	LastError   string    `json:"lastError,omitempty" doc:"Why the last attempt failed, with the fix."`
	Failures    int       `json:"failures" doc:"Attempts that failed in a row."`
	Files       int       `json:"files"`
	Bytes       int64     `json:"bytes"`
	Running     bool      `json:"running"`
}

// Publish uploads files and switches to them: assets first, the index
// last, then the switch. Nothing is switched unless every Put worked.
func Publish(ctx context.Context, t Target, files []File) (int64, error) {
	sort.SliceStable(files, func(i, j int) bool {
		return files[i].Path != IndexFile && files[j].Path == IndexFile
	})
	hashes, sizes := map[string]string{}, map[string]int64{}
	var total int64
	hasIndex := false
	for _, f := range files {
		h, err := t.Put(ctx, f)
		if err != nil {
			return 0, err
		}
		hashes[f.Path], sizes[f.Path] = h, int64(len(f.Data))
		total += int64(len(f.Data))
		hasIndex = hasIndex || f.Path == IndexFile
	}
	if !hasIndex {
		return 0, errors.New("the copy has no index.html")
	}
	return total, t.Switch(ctx, hashes, sizes)
}

// Publisher keeps the copy fresh. Fill the fields, then Run; Touch after a
// change.
type Publisher struct {
	Target func(ctx context.Context) (Target, error) // nil target: publishing is off
	// Render draws the copy and a key that changes only when what it shows
	// changes (not its "checked" time).
	Render   func(ctx context.Context) ([]File, string, error)
	Interval func() time.Duration
	Debounce func() time.Duration
	// Refresh: on the timer, an unchanged copy older than this is published
	// anyway so the time it shows stays recent; nil: always.
	Refresh func() time.Duration
	// AlertAfter failures in a row raise one alert (Alert), and one more when it works again.
	AlertAfter func() int
	Alert      func(ctx context.Context, failed bool, st PublishState)
	Now        func() time.Time

	mu      sync.Mutex
	st      PublishState
	lastSum string
	alerted bool
	dirty   chan struct{}
	once    sync.Once
}

func (p *Publisher) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

func (p *Publisher) init() { p.once.Do(func() { p.dirty = make(chan struct{}, 1) }) }

// Touch asks for a new copy after the debounce.
func (p *Publisher) Touch() {
	p.init()
	select {
	case p.dirty <- struct{}{}:
	default:
	}
}

// State is the copy's state.
func (p *Publisher) State() PublishState {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.st
}

// Once makes a copy now. It skips the upload when the files did not change
// since the last good copy, unless force (the timer refreshes the shown time).
func (p *Publisher) Once(ctx context.Context, force bool) error {
	t, err := p.Target(ctx)
	if err != nil || t == nil {
		return err
	}
	files, key, err := p.Render(ctx)
	if err == nil {
		p.mu.Lock()
		same := key == p.lastSum && p.st.Failures == 0 && !force
		p.st.Running, p.st.LastAttempt = true, p.now().UTC()
		p.mu.Unlock()
		if same {
			p.mu.Lock()
			p.st.Running = false
			p.mu.Unlock()
			return nil
		}
		var n int64
		n, err = Publish(ctx, t, files)
		if err == nil {
			p.mu.Lock()
			p.lastSum, p.st.Files, p.st.Bytes = key, len(files), n
			p.mu.Unlock()
		}
	}
	p.mu.Lock()
	p.st.Running = false
	p.st.LastAttempt = p.now().UTC()
	if err != nil {
		p.st.Failures++
		p.st.LastError = err.Error()
	} else {
		p.st.Failures, p.st.LastError, p.st.LastSuccess = 0, "", p.now().UTC()
	}
	st, limit := p.st, 3
	if p.AlertAfter != nil {
		limit = p.AlertAfter()
	}
	raise := err != nil && st.Failures >= limit && !p.alerted
	clear := err == nil && p.alerted
	if raise {
		p.alerted = true
	}
	if clear {
		p.alerted = false
	}
	p.mu.Unlock()
	if (raise || clear) && p.Alert != nil {
		p.Alert(ctx, raise, st)
	}
	return err
}

// Run publishes on changes (after the debounce) and every Interval; after
// a failure it retries with backoff (30 s, doubling, at most Interval).
func (p *Publisher) Run(ctx context.Context) {
	p.init()
	next := p.now() // a copy at start
	for {
		wait := max(next.Sub(p.now()), 0)
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-p.dirty:
			t.Stop()
			if d := p.Debounce(); d > 0 { // let a burst of edits settle
				td := time.NewTimer(d)
				select {
				case <-ctx.Done():
					td.Stop()
					return
				case <-td.C:
				}
			}
			for len(p.dirty) > 0 {
				<-p.dirty
			}
			next = p.after(p.Once(ctx, false))
		case <-t.C:
			force := p.Refresh == nil || p.now().Sub(p.State().LastSuccess) >= p.Refresh()
			next = p.after(p.Once(ctx, force))
		}
	}
}

func (p *Publisher) after(err error) time.Time {
	iv := p.Interval()
	if err == nil {
		return p.now().Add(iv)
	}
	back := 30 * time.Second
	for i := 1; i < p.State().Failures && back < iv; i++ {
		back *= 2
	}
	return p.now().Add(min(back, iv))
}

// PageURL is where the page lives for links in mail and feeds: the first
// custom domain that is ready, otherwise the default address. A domain that
// is still waiting for DNS or its certificate never replaces a working one.
func PageURL(def string, domains []DomainState) string {
	for _, d := range domains {
		if d.Ready {
			return "https://" + d.Host
		}
	}
	return def
}

// DomainState is a custom domain of the copy's site.
type DomainState struct {
	Host  string `json:"host"`
	Ready bool   `json:"ready" doc:"DNS points at Kild and the certificate is issued."`
	// Step says what is missing, in a sentence, when not ready.
	Step string `json:"step,omitempty"`
}
