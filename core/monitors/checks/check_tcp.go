package checks

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"strconv"
	"time"
)

// runTCP connects, writes Send and, with Expect, reads until the reply holds
// it. A port that accepts and then says nothing is up unless an expect is set
// (the form says so): connecting is the check.
func runTCP(ctx context.Context, s Spec, o Options, timeout time.Duration) Result {
	addr := net.JoinHostPort(s.Host, strconv.Itoa(s.Port))
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	start := time.Now()
	conn, err := Dialer(timeout, o.AllowLocal, o.hint()).DialContext(ctx, "tcp", addr)
	if err != nil {
		return Result{Value: -1, Reason: dialReason(err), Message: fmt.Sprintf("Connecting to %s failed after %s: %v", addr, round(time.Since(start)), err)}
	}
	defer func() { _ = conn.Close() }()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	connected := time.Since(start)
	if s.Send != "" {
		if _, err := conn.Write([]byte(Unescape(s.Send))); err != nil {
			return Result{Value: -1, Reason: dialReason(err), Message: fmt.Sprintf("Connected to %s, but sending failed: %v", addr, err)}
		}
	}
	if s.Expect == "" {
		return Result{Up: true, Value: ms(connected), Message: fmt.Sprintf("Connected to %s in %s.", addr, round(connected))}
	}
	want := []byte(Unescape(s.Expect))
	limit := o.MaxBody
	if limit <= 0 {
		limit = 64 << 10
	}
	var got []byte
	buf := make([]byte, 4096)
	for int64(len(got)) < limit {
		n, err := conn.Read(buf)
		got = append(got, buf[:n]...)
		if bytes.Contains(got, want) {
			el := time.Since(start)
			return Result{Up: true, Value: ms(el), Message: fmt.Sprintf("%s answered with %q in %s.", addr, s.Expect, round(el))}
		}
		if err != nil {
			break
		}
	}
	if len(got) == 0 {
		return Result{Value: ms(time.Since(start)), Reason: "expect",
			Message: fmt.Sprintf("Connected to %s, but nothing came back within %s; expected %q.", addr, round(timeout), s.Expect)}
	}
	return Result{Value: ms(time.Since(start)), Reason: "expect",
		Message: fmt.Sprintf("%s answered %q, which does not contain %q.", addr, clip(got, 80), s.Expect)}
}

func clip(b []byte, n int) string {
	if len(b) > n {
		return string(b[:n]) + "…"
	}
	return string(b)
}
