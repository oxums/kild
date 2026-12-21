package checks

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

func normalizeHTTP(s *Spec) error {
	if s.Method == "" {
		s.Method = http.MethodGet
	}
	if s.ExpectStatus == "" {
		s.ExpectStatus = "200-399"
	}
	switch s.Method {
	case http.MethodGet, http.MethodHead, http.MethodPost:
	default:
		return fmt.Errorf("method %q: use GET, HEAD or POST", s.Method)
	}
	u, err := url.Parse(s.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("url %q: give a full http:// or https:// address", s.URL)
	}
	if _, err := ParseStatus(s.ExpectStatus); err != nil {
		return fmt.Errorf("expectStatus: %w", err)
	}
	return nil
}

// ParseStatus reads "200-399,404" into ranges.
func ParseStatus(s string) ([][2]int, error) {
	var out [][2]int
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		lo, hi, isRange := strings.Cut(part, "-")
		a, err1 := strconv.Atoi(strings.TrimSpace(lo))
		b := a
		var err2 error
		if isRange {
			b, err2 = strconv.Atoi(strings.TrimSpace(hi))
		}
		if err1 != nil || err2 != nil || a < 100 || b > 599 || a > b {
			return nil, fmt.Errorf("%q is not a status code or range like 200-399", part)
		}
		out = append(out, [2]int{a, b})
	}
	return out, nil
}

func httpClient(timeout time.Duration, o Options) *http.Client {
	d := Dialer(timeout, o.AllowLocal, o.hint())
	tr := &http.Transport{DialContext: d.DialContext, TLSHandshakeTimeout: timeout, ResponseHeaderTimeout: timeout,
		TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: o.Roots}, DisableKeepAlives: true}
	return &http.Client{Transport: tr, Timeout: timeout, CheckRedirect: func(_ *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("more than 5 redirects")
		}
		return nil
	}}
}

func runHTTP(ctx context.Context, s Spec, o Options, timeout time.Duration) Result {
	method := s.Method
	if method == "" {
		method = http.MethodGet
	}
	req, err := http.NewRequestWithContext(ctx, method, s.URL, nil)
	if err != nil {
		return Result{Value: -1, Reason: "error", Message: fmt.Sprintf("%s is not a URL Kild can request: %v", s.URL, err)}
	}
	ua := o.UserAgent
	if ua == "" {
		ua = "kild-uptime"
	}
	req.Header.Set("User-Agent", ua)
	start := time.Now()
	res, err := httpClient(timeout, o).Do(req)
	elapsed := time.Since(start)
	if err != nil {
		return Result{Value: -1, Reason: dialReason(err), Message: fmt.Sprintf("%s %s failed after %s: %v", method, s.URL, round(elapsed), err)}
	}
	defer func() { _ = res.Body.Close() }()
	ranges, _ := ParseStatus(firstNonEmpty(s.ExpectStatus, "200-399"))
	okStatus := false
	for _, r := range ranges {
		okStatus = okStatus || (res.StatusCode >= r[0] && res.StatusCode <= r[1])
	}
	v := ms(elapsed)
	if !okStatus {
		return Result{Value: v, Reason: "status", Message: fmt.Sprintf("%s answered %s in %s; expected %s.", s.URL, res.Status, round(elapsed), firstNonEmpty(s.ExpectStatus, "200-399"))}
	}
	if s.Keyword != "" {
		limit := o.MaxBody
		if limit <= 0 {
			limit = 1 << 20
		}
		body, _ := io.ReadAll(io.LimitReader(res.Body, limit))
		if !strings.Contains(string(body), s.Keyword) {
			return Result{Value: v, Reason: "keyword", Message: fmt.Sprintf("%s answered %s but the body does not contain %q.", s.URL, res.Status, s.Keyword)}
		}
	}
	if s.MaxMs > 0 && v > s.MaxMs {
		return Result{Value: v, Reason: "slow", Message: fmt.Sprintf("%s answered %s in %s, slower than %sms.", s.URL, res.Status, round(elapsed), strconv.FormatFloat(s.MaxMs, 'f', -1, 64))}
	}
	return Result{Up: true, Value: v, Message: fmt.Sprintf("%s answered %s in %s.", s.URL, res.Status, round(elapsed))}
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}
