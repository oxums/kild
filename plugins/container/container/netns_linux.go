//go:build linux

package container

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"os"
	"runtime"
	"strconv"
	"strings"

	"connectrpc.com/connect"
	"golang.org/x/sys/unix"
)

// nsDial dials one literal address from a fresh OS thread that joined the
// network namespace of pid. The thread stays locked and is discarded when
// the goroutine ends, so no other goroutine ever runs in that namespace.
func nsDial(ctx context.Context, pid uint32, network, addr string) (net.Conn, error) {
	type result struct {
		c   net.Conn
		err error
	}
	ch := make(chan result, 1)
	go func() {
		runtime.LockOSThread() // never unlocked: the runtime retires the thread
		fd, err := unix.Open(fmt.Sprintf("/proc/%d/ns/net", pid), unix.O_RDONLY|unix.O_CLOEXEC, 0)
		if err != nil {
			ch <- result{nil, err}
			return
		}
		err = unix.Setns(fd, unix.CLONE_NEWNET)
		_ = unix.Close(fd)
		if err != nil {
			ch <- result{nil, fmt.Errorf("join the workload's network namespace: %w", err)}
			return
		}
		var d net.Dialer
		c, err := d.DialContext(ctx, network, addr) // a literal address: dialled on this goroutine
		ch <- result{c, err}
	}()
	r := <-ch
	return r.c, r.err
}

// dialInWorkload resolves host with the workload's own resolver
// (/etc/resolv.conf inside it) and dials it from inside its namespace.
func dialInWorkload(ctx context.Context, pid uint32, host string, port uint32) (net.Conn, error) {
	if host == "" || host == "localhost" {
		host = "127.0.0.1"
	}
	ips := []string{host}
	if net.ParseIP(host) == nil {
		ns := workloadNameserver(pid)
		if ns == "" {
			return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("the workload has no nameserver in /etc/resolv.conf to resolve %s; forward to an IP address instead", host))
		}
		r := &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return nsDial(ctx, pid, network, net.JoinHostPort(ns, "53"))
		}}
		addrs, err := r.LookupHost(ctx, host)
		if err != nil || len(addrs) == 0 {
			return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("%s does not resolve inside the workload (nameserver %s): %v. Use the service's .internal name or an IP", host, ns, err))
		}
		ips = addrs
	}
	var last error
	for _, ip := range ips {
		if a := net.ParseIP(ip); a != nil && a.Equal(net.IPv4(169, 254, 169, 254)) {
			return nil, connect.NewError(connect.CodePermissionDenied, fmt.Errorf("%s resolves to the cloud metadata address, which is never forwarded", host))
		}
		c, err := nsDial(ctx, pid, "tcp", net.JoinHostPort(ip, strconv.Itoa(int(port))))
		if err == nil {
			return c, nil
		}
		last = err
	}
	return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("nothing answers on %s:%d inside the workload (%w). Is the app listening on that port and address?", host, port, last))
}

func workloadNameserver(pid uint32) string {
	f, err := os.Open(fmt.Sprintf("/proc/%d/root/etc/resolv.conf", pid))
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) >= 2 && fields[0] == "nameserver" && net.ParseIP(fields[1]) != nil {
			return fields[1]
		}
	}
	return ""
}
