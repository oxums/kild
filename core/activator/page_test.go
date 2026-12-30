package activator

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/router"
)

const chrome = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/140.0 Safari/537.36"

// sleeper is a target that wakes when wake is called with nil, or fails.
type sleeper struct {
	addr  string
	mu    sync.Mutex
	st    Status
	done  chan struct{}
	err   error
	asked atomic.Int32 // wakes asked for
}

func (s *sleeper) status(Key) Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.st
}

func (s *sleeper) set(st Status) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.st = st
}

func (s *sleeper) wake(err error) { s.set(Status{}); s.err = err; close(s.done) }

func newSleeper(t *testing.T, o Options) *sleeper {
	t.Helper()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") != "" {
			c, _, _ := w.(http.Hijacker).Hijack()
			_, _ = io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
			_ = c.Close()
			return
		}
		b, _ := io.ReadAll(r.Body)
		_, _ = io.WriteString(w, r.Method+" "+string(b))
	}))
	t.Cleanup(up.Close)
	s := &sleeper{done: make(chan struct{}), st: Status{Step: StepStart, Began: time.Now()}}
	o.Status = s.status
	o.Label = func(Key) string { return "Grafana" }
	o.Page = func(_ Key, p Page) (string, int) {
		return router.Fill(KildPage(p, true), "Grafana", 5, "", router.DefaultAccent), 5
	}
	if o.PageAfter == nil {
		o.PageAfter = func(Key) time.Duration { return 50 * time.Millisecond }
	}
	a := New(func(ctx context.Context, k Key) (string, error) {
		s.asked.Add(1)
		select {
		case <-s.done:
			return strings.TrimPrefix(up.URL, "http://"), s.err
		case <-ctx.Done():
			return "", errors.New("still starting (deploy.sleep.wake_timeout)")
		}
	}, o)
	t.Cleanup(func() { a.Close() })
	addr, err := a.Endpoint(Key{Deployment: "d", Port: 80, Proto: "http"})
	if err != nil {
		t.Fatal(err)
	}
	s.addr = addr
	return s
}

func (s *sleeper) do(t *testing.T, method, body string, h ...string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest(method, "http://"+s.addr+"/x", strings.NewReader(body))
	if body == "" {
		req.Body, req.ContentLength = nil, 0
	}
	req.Header.Set("User-Agent", chrome)
	req.Header.Set("Accept", "text/html")
	for i := 0; i < len(h); i += 2 {
		req.Header.Set(h[i], h[i+1])
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Error(err)
		return &http.Response{Header: http.Header{}}, ""
	}
	b, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	return res, string(b)
}

// Only a page load gets the page. Everything else waits for the service and
// gets its own answer, with its body.
func TestOnlyPageLoadsGetThePage(t *testing.T) {
	s := newSleeper(t, Options{})
	res, body := s.do(t, "GET", "")
	if res.StatusCode != 503 || res.Header.Get("Cache-Control") != "no-store" || res.Header.Get("Retry-After") != "5" || res.Header.Get(HeaderWake) != "waking" ||
		!strings.Contains(body, `<h1 id="t">Starting</h1>`) || !strings.Contains(body, `data-retry="5"`) || strings.Contains(body, "{{") {
		t.Fatalf("page load: %d %v", res.StatusCode, res.Header)
	}
	held := []struct {
		name, method, body string
		h                  []string
		want               string
	}{
		{"HEAD", "HEAD", "", nil, ""},
		{"favicon", "GET", "", []string{"Sec-Fetch-Dest", "image", "Accept", "image/avif,*/*"}, "GET "},
		{"script", "GET", "", []string{"Sec-Fetch-Dest", "script", "Accept", "*/*"}, "GET "},
		{"fetch of the app", "GET", "", []string{"Sec-Fetch-Dest", "empty", "Accept", "*/*"}, "GET "},
		{"htmx", "GET", "", []string{"Sec-Fetch-Dest", "empty", "Accept", "text/html, */*"}, "GET "},
		{"program", "GET", "", []string{"User-Agent", "curl/8.9", "Accept", "*/*"}, "GET "},
		{"form", "POST", "a=1", []string{"Sec-Fetch-Dest", "document"}, "POST a=1"},
		{"API with a body", "PUT", "{}", []string{"Accept", "application/json"}, "PUT {}"},
		{"GET with a body", "GET", "q", nil, "GET q"},
	}
	var wg sync.WaitGroup
	var early atomic.Bool
	early.Store(true)
	for _, c := range held {
		wg.Go(func() {
			res, got := s.do(t, c.method, c.body, c.h...)
			if early.Load() || res.StatusCode != 200 || got != c.want {
				t.Errorf("%s: early %v, %d %q", c.name, early.Load(), res.StatusCode, got)
			}
		})
	}
	wg.Go(func() { // a WebSocket
		conn, err := net.Dial("tcp", s.addr)
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = io.WriteString(conn, "GET /ws HTTP/1.1\r\nHost: x\r\nUser-Agent: "+chrome+"\r\nAccept: text/html\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
		if line, _ := bufio.NewReader(conn).ReadString('\n'); !strings.Contains(line, "101") {
			t.Errorf("WebSocket: %q", line)
		}
	})
	time.Sleep(200 * time.Millisecond) // past page_after
	early.Store(false)
	s.wake(nil)
	wg.Wait()
	if res, body := s.do(t, "GET", ""); res.StatusCode != 200 || body != "GET " {
		t.Fatalf("awake: %d %q", res.StatusCode, body)
	}
}

// A service that is up within page_after answers itself, with no page.
func TestQuickWakeHasNoPage(t *testing.T) {
	s := newSleeper(t, Options{PageAfter: func(Key) time.Duration { return 5 * time.Second }})
	time.AfterFunc(100*time.Millisecond, func() { s.wake(nil) })
	if res, body := s.do(t, "GET", ""); res.StatusCode != 200 || body != "GET " {
		t.Fatalf("quick wake: %d", res.StatusCode)
	}
}

// The page loading again (its script's fetch, over HTTPS with Sec-Fetch-Dest:
// empty) gets the next one at once, with the step of now, also past the limit of
// held requests, and asks for no wake. Then it gets the service.
func TestThePageLoadsAgain(t *testing.T) {
	s := newSleeper(t, Options{PageAfter: func(Key) time.Duration { return 300 * time.Millisecond }, MaxWait: func() time.Duration { return 400 * time.Millisecond }})
	began := time.Now()
	if res, body := s.do(t, "GET", ""); res.StatusCode != 503 || time.Since(began) < 250*time.Millisecond || !strings.Contains(body, "Grafana was asleep") {
		t.Fatalf("first: %d after %s", res.StatusCode, time.Since(began))
	}
	asked := s.asked.Load()
	time.Sleep(200 * time.Millisecond)
	for _, c := range []struct {
		st   Status
		want string
	}{
		{Status{Step: StepMachine}, "Waiting for a machine with room for Grafana."},
		{Status{Step: StepPull}, "Pulling the image of Grafana."},
		{Status{Step: StepPull, DoneBytes: 45e6, TotalBytes: 120e6}, "Pulling the image of Grafana: 45 MB of 120 MB."},
		{Status{Step: StepHealth, Usual: 8200 * time.Millisecond}, "gets ready to answer. This usually takes about 8s."},
	} {
		c.st.Began = began
		s.set(c.st)
		again := time.Now()
		res, body := s.do(t, "GET", "", "Sec-Fetch-Dest", "empty", "Sec-Fetch-Mode", "cors")
		if res.StatusCode != 503 || time.Since(again) > 200*time.Millisecond || !strings.Contains(body, c.want) || !strings.Contains(body, `content="waking"`) {
			t.Fatalf("%s: %d after %s", c.want, res.StatusCode, time.Since(again))
		}
	}
	if n := s.asked.Load(); n != asked {
		t.Fatalf("loading again asked for %d more wakes", n-asked)
	}
	s.wake(nil)
	if res, body := s.do(t, "GET", "", "Sec-Fetch-Dest", "empty"); res.StatusCode != 200 || body != "GET " {
		t.Fatalf("awake: %d %q", res.StatusCode, body)
	}
}

// Without the page a request past the limit gets 503 in plain text.
func TestHeldToTheLimit(t *testing.T) {
	s := newSleeper(t, Options{MaxWait: func() time.Duration { return 300 * time.Millisecond }})
	began := time.Now()
	res, body := s.do(t, "GET", "", "Accept", "application/json", "Sec-Fetch-Dest", "empty")
	if res.StatusCode != 503 || res.Header.Get("Retry-After") == "" || res.Header.Get("Cache-Control") != "no-store" || !strings.HasPrefix(body, "Kild: ") || time.Since(began) < 250*time.Millisecond {
		t.Fatalf("%d after %s: %q", res.StatusCode, time.Since(began), body)
	}
}

// Why it failed: a visitor reads a sentence, somebody signed in gets the logs,
// a program the whole reason, and a form is told that it was not sent.
func TestFailedPages(t *testing.T) {
	s := newSleeper(t, Options{Link: func(r *http.Request, _ Key) string { return r.Header.Get("X-Test-Link") }})
	s.wake(&Failure{Reason: "pull", Visitor: "Its image could not be downloaded <b>.", Again: 30 * time.Second, Err: errors.New("401 from registry.internal, see pullStallMs")})
	res, body := s.do(t, "GET", "")
	if res.StatusCode != 503 || res.Header.Get("Retry-After") != "30" || res.Header.Get(HeaderWake) != "failed" || !strings.Contains(body, "downloaded &lt;b&gt;.") ||
		strings.Contains(body, "registry.internal") || strings.Contains(body, "https://kild.test") || !strings.Contains(body, `<h1 id="t">Still asleep</h1>`) || strings.Contains(body, "<script>") || strings.Contains(body, `http-equiv="refresh"`) {
		t.Fatalf("visitor: %d %v", res.StatusCode, res.Header)
	}
	if _, body = s.do(t, "GET", "", "X-Test-Link", "https://kild.test/p/1"); !strings.Contains(body, "https://kild.test/p/1") {
		t.Fatal("no way to the logs for somebody with access")
	}
	if res, body = s.do(t, "GET", "", "User-Agent", "curl/8.9", "Accept", "*/*"); !strings.HasPrefix(body, "Kild: Grafana was asleep") || !strings.Contains(body, "could not be downloaded") || strings.Contains(body, "registry.internal") || res.Header.Get("Retry-After") != "30" || res.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("program: %q", body)
	}
	if _, body = s.do(t, "POST", "a=1", "Sec-Fetch-Dest", "document"); !strings.Contains(body, "was not delivered") || strings.Contains(body, "<script>") {
		t.Fatal("a form: it must say that it was not sent, and never send it again")
	}
	if _, body = s.do(t, "POST", "{}", "Accept", "application/json", "Sec-Fetch-Dest", "empty"); !strings.HasPrefix(body, "Kild: ") {
		t.Fatalf("an API call: %q", body)
	}
	for _, h := range []string{"HX-Request", "Turbo-Frame", "X-Requested-With"} {
		if _, body = s.do(t, "GET", "", h, "true"); !strings.HasPrefix(body, "Kild: ") {
			t.Errorf("a script's request (%s) got the page", h)
		}
	}
	s.err = &Failure{Reason: "gone", Visitor: "It is being replaced or was stopped just now.", Err: errors.New("x")}
	if res, body = s.do(t, "GET", ""); res.Header.Get(HeaderWake) != "waking" || !strings.Contains(body, "being replaced") || !strings.Contains(body, "<script>") {
		t.Fatal("the next deployment takes over: the page must load again")
	}
}

// Kild's page has its next request held, so the visitor gets the service the moment
// it is up; what holds too long, or too many, get the page with the step of now.
func TestThePageIsHeld(t *testing.T) {
	held := atomic.Int32{}
	held.Store(100)
	s := newSleeper(t, Options{MaxHeld: func() int { return int(held.Load()) }})
	s.set(Status{Step: StepHealth, Began: time.Now().Add(-time.Minute)})
	ask := func(wait string) (int, time.Duration) {
		began := time.Now()
		res, _ := s.do(t, "GET", "", "Sec-Fetch-Dest", "empty", "Prefer", wait)
		return res.StatusCode, time.Since(began)
	}
	if res, _ := s.do(t, "GET", "", "Prefer", "wait=1", "Sec-Fetch-Dest", "empty"); res.StatusCode != 503 || res.Header.Get("Preference-Applied") != "wait" {
		t.Fatalf("not up within its wait: %d %v", res.StatusCode, res.Header)
	}
	for _, bad := range []string{"wait=", "wait=-1", "wait=99999999", "respond-async"} {
		if code, took := ask(bad); code != 503 || took > 500*time.Millisecond {
			t.Fatalf("%s: %d after %s", bad, code, took)
		}
	}
	held.Store(1) // the one place is not for a page that asks again
	if code, took := ask("wait=30"); code != 503 || took > 500*time.Millisecond {
		t.Fatalf("no place: %d after %s", code, took)
	}
	held.Store(100)
	time.AfterFunc(100*time.Millisecond, func() { s.wake(nil) })
	if code, took := ask("wait=30"); code != 200 || took > 5*time.Second {
		t.Fatalf("up meanwhile: %d after %s", code, took)
	}
}
