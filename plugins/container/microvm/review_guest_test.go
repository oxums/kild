package microvm

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	filesv1 "github.com/lu2000luk/kild/gen/kild/files/v1"
	guestv1 "github.com/lu2000luk/kild/gen/kild/guest/v1"
	"github.com/lu2000luk/kild/plugins/container/container"
)

// TestGuestSlowAnswer: a guest that takes longer than the setting allows, for
// example to delete a large folder, ends in an error that names the setting.
func TestGuestSlowAnswer(t *testing.T) {
	dir := fakeGuest(t, func(p *peer, _ *guestv1.Open) { _, _ = p.recv() })
	const wait = 100 * time.Millisecond
	for name, c := range map[string]struct {
		setting string
		ask     func(ctx context.Context) error
	}{
		"files": {"requestTimeoutMs", func(ctx context.Context) error {
			_, err := guestFiles(ctx, dir.vsock(), wait, &filesv1.FilesRequest{})
			return err
		}},
		"read": {"requestTimeoutMs", func(ctx context.Context) error {
			return guestReadFile(ctx, dir.vsock(), wait, &filesv1.ReadFileRequest{}, func(*filesv1.ReadFileResponse) error { return nil })
		}},
		"reload": {"requestTimeoutMs", func(ctx context.Context) error {
			return guestReload(ctx, dir.vsock(), wait, "/x", nil)
		}},
		"exec": {"requestTimeoutMs", func(ctx context.Context) error {
			_, err := guestExec(ctx, dir.vsock(), wait, container.VMExec{Args: []string{"true"}})
			return err
		}},
		"dial": {"requestTimeoutMs", func(ctx context.Context) error {
			_, err := guestDial(ctx, dir.vsock(), wait, "", 80)
			return err
		}},
		"stats": {"statsTimeoutMs", func(ctx context.Context) error {
			_, err := guestStats(ctx, dir.vsock(), wait)
			return err
		}},
	} {
		if err := c.ask(t.Context()); connect.CodeOf(err) != connect.CodeDeadlineExceeded || !strings.Contains(err.Error(), c.setting) {
			t.Errorf("%s: %v", name, err)
		}
		// Whoever asked gave up: that is not the setting's doing.
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := c.ask(ctx); err == nil || strings.Contains(err.Error(), c.setting) {
			t.Errorf("%s, given up: %v", name, err)
		}
	}
}

// TestGuestProbe: kild-init sends an empty message to find out whether the
// host is still there. It is neither data nor an end.
func TestGuestProbe(t *testing.T) {
	dir := fakeGuest(t, func(p *peer, o *guestv1.Open) {
		p.opened(1)
		if o.GetExec() != nil {
			for _, s := range []string{"a", "", "b"} {
				_ = p.send(&guestv1.FromGuest{Msg: &guestv1.FromGuest_Stdout{Stdout: []byte(s)}})
			}
			_ = p.send(&guestv1.FromGuest{Msg: &guestv1.FromGuest_ExecExit{ExecExit: &guestv1.ExecExit{Code: 4}}})
		} else {
			for _, s := range []string{"", "a", "", "b"} {
				_ = p.send(&guestv1.FromGuest{Msg: &guestv1.FromGuest_Data{Data: []byte(s)}})
			}
			_ = p.send(&guestv1.FromGuest{Msg: &guestv1.FromGuest_End{End: &guestv1.End{}}})
		}
		// kild-init leaves hanging up to the host.
		for {
			if _, err := p.recv(); err != nil {
				return
			}
		}
	})
	var out bytes.Buffer
	if code, err := guestExec(t.Context(), dir.vsock(), 5*time.Second, container.VMExec{Args: []string{"x"}, Stdout: &out}); err != nil || code != 4 || out.String() != "ab" {
		t.Fatalf("exec: %d %q %v", code, out.String(), err)
	}
	c, err := guestDial(t.Context(), dir.vsock(), 5*time.Second, "", 80)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	var got []byte
	buf := make([]byte, 8)
	for {
		n, err := c.Read(buf)
		if got = append(got, buf[:n]...); errors.Is(err, io.EOF) {
			break
		}
		if err != nil || n == 0 {
			t.Fatalf("dial: read %d bytes: %v", n, err)
		}
	}
	if string(got) != "ab" {
		t.Fatalf("dial: %q", got)
	}
}
