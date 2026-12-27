package deploy

import (
	"strings"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/domain"
	containerv1 "github.com/lu2000luk/kild/gen/kild/container/v1"
)

func layer(id, status string, cur, total uint64) *containerv1.PullLayer {
	return &containerv1.PullLayer{Id: id, Status: status, Current: cur, Total: total}
}

func TestPullTrackerBytesSpeedEta(t *testing.T) {
	tr := newPullTracker(&domain.Deployment{ID: "d1", ResourceID: "r1"}, "gitlab/gitlab-ce:19.6.4-ce.0")
	t0 := time.UnixMilli(1_000_000)
	report := func(phase string, ls ...*containerv1.PullLayer) []*containerv1.ImagePull {
		return []*containerv1.ImagePull{{Phase: phase, StartedAtMs: t0.UnixMilli(), Layers: ls}}
	}

	// An unknown size: no ETA; a layer already here counts for neither side.
	tr.observe(t0, 5*time.Second, report("downloading", layer("a", "exists", 0, 0), layer("b", "downloading", 0, 1000), layer("c", "waiting", 0, 0)))
	st, ok := tr.state()
	if !ok || st.TotalBytes != 1000 || st.DoneBytes != 0 || st.LayersUnknown != 1 || st.EtaMs != -1 {
		t.Fatalf("first sample: %+v", st)
	}

	// The first rate primes the average: 500 B in 1 s.
	tr.observe(t0.Add(time.Second), 5*time.Second, report("downloading", layer("a", "exists", 0, 0), layer("b", "downloading", 500, 1000), layer("c", "downloading", 0, 3000)))
	st, _ = tr.state()
	if st.DoneBytes != 500 || st.TotalBytes != 4000 || st.LayersUnknown != 0 || st.BytesPerSec != 500 {
		t.Fatalf("second sample: %+v", st)
	}
	if st.EtaMs != 7000 { // 3500 B left at 500 B/s
		t.Fatalf("eta %d, want 7000", st.EtaMs)
	}

	// A faster second (2000 B/s) moves the average part of the way: 500 + (1 - e^-0.2)·1500 ≈ 772.
	tr.observe(t0.Add(2*time.Second), 5*time.Second, report("downloading", layer("a", "exists", 0, 0), layer("b", "downloaded", 1000, 1000), layer("c", "downloading", 1500, 3000)))
	st, _ = tr.state()
	if st.DoneBytes != 2500 || st.BytesPerSec < 770 || st.BytesPerSec > 775 {
		t.Fatalf("third sample: done %d speed %.0f", st.DoneBytes, st.BytesPerSec)
	}

	// Extracting: every byte is down; extraction progress does not count as download.
	was, is := tr.observe(t0.Add(3*time.Second), 5*time.Second, report("extracting", layer("a", "exists", 0, 0), layer("b", "extracting", 10, 1000), layer("c", "downloaded", 3000, 3000)))
	st, _ = tr.state()
	if was != PullDownloading || is != PullExtracting || st.DoneBytes != 4000 || st.BytesPerSec != 0 || st.EtaMs != -1 {
		t.Fatalf("extracting: %s→%s %+v", was, is, st)
	}

	done := report("done", layer("a", "exists", 0, 0), layer("b", "done", 1000, 1000), layer("c", "done", 3000, 3000))
	done[0].FinishedAtMs = t0.Add(48 * time.Second).UnixMilli()
	tr.observe(t0.Add(49*time.Second), 5*time.Second, done)
	st, _ = tr.state()
	if got := pullLine(st); got != "Pulled gitlab/gitlab-ce:19.6.4-ce.0 (4.0 kB) in 48s; 1 of 3 layers were already here" {
		t.Fatalf("line %q", got)
	}
}

func TestPullTrackerReplicasAndFailure(t *testing.T) {
	tr := newPullTracker(&domain.Deployment{ID: "d1"}, "app:1")
	now := time.Now()
	// Two replicas share layers: the furthest along per layer, the phase of the one furthest behind.
	tr.observe(now, time.Second, []*containerv1.ImagePull{
		{Phase: "extracting", Layers: []*containerv1.PullLayer{layer("x", "downloaded", 100, 100)}},
		{Phase: "downloading", Layers: []*containerv1.PullLayer{layer("x", "downloading", 40, 100)}},
	})
	st, _ := tr.state()
	if st.Phase != PullDownloading || len(st.Layers) != 1 || st.Layers[0].Status != "downloaded" || st.DoneBytes != 100 {
		t.Fatalf("merge: %+v", st)
	}
	_, is := tr.observe(now.Add(time.Second), time.Second, []*containerv1.ImagePull{{Phase: "failed", Error: "the registry refused access to app:1. Add a login …: 401 Unauthorized"}})
	st, _ = tr.state()
	if is != PullFailed || st.Reason != "auth" || st.FinishedAt == nil || !strings.Contains(st.Error, "Add a login") {
		t.Fatalf("failed: %+v", st)
	}

	cached := newPullTracker(&domain.Deployment{ID: "d2"}, "app:1")
	cached.observe(now, time.Second, []*containerv1.ImagePull{{Phase: "done", Cached: true}})
	if st, _ := cached.state(); pullLine(st) != "Image app:1 is already on this server: nothing to pull" {
		t.Fatalf("cached line %q", pullLine(st))
	}
	if _, ok := newPullTracker(&domain.Deployment{ID: "d3"}, "x").state(); ok {
		t.Fatal("no report yet must not be a pull")
	}
}

func TestPullReason(t *testing.T) {
	for msg, want := range map[string]string{
		"docker.io/library/nope:1 was not found in its registry. Check the name and tag": "not_found",
		"pull x: manifest unknown. Check the image name and tag":                         "not_found",
		"the registry refused access to x: 403 Forbidden":                                "auth",
		"pull x: unauthorized: authentication required":                                  "auth",
		`pull x: Head "https://x/v2/a/manifests/1": no basic auth credentials`:           "auth",
		"x has no linux/riscv64 image (the registry offers other architectures only)":    "platform",
		"the registry rate-limited pulls of x: toomanyrequests":                          "rate_limit",
		"the disk filled up while pulling x: no space left on device":                    "no_space",
		"not pulling x: only 0.4 GiB free on the disk holding /var/lib/containerd":       "no_space",
		"cannot resolve the registry host for x: dial tcp: lookup ghcr.io: no such host": "network",
		"pull x: Get https://r/v2/: net/http: TLS handshake timeout":                     "network",
		"pull x: the download stalled: nothing arrived for 2m0s (at 3.0 of 9.0 MB)":      "stalled",
		"the registry's TLS certificate for x is not trusted: x509: unknown authority":   "tls",
		"something else": "other",
	} {
		if got := pullReason(msg); got != want {
			t.Errorf("%q: %s, want %s", msg, got, want)
		}
	}
}
