//go:build linux

package container

import (
	"encoding/binary"
	"errors"
	"fmt"
	"runtime"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// The kernel's INET_DIAG interface (sock_diag(7)), which `ss` uses: a dump per
// protocol and family of the network namespace the socket was opened in.
const (
	inetDiagReqLen = 56 // struct inet_diag_req_v2
	inetDiagMsgLen = 72 // struct inet_diag_msg
	inetDiagInfo   = 2  // INET_DIAG_INFO: struct tcp_info
	tcpEstablished = 1
	tcpCloseWait   = 8
	tcpListen      = 10
)

// sockets reads the TCP and UDP sockets in the network namespace of pid.
func sockets(pid uint32) ([]sock, error) {
	type result struct {
		s   []sock
		err error
	}
	ch := make(chan result, 1)
	go func() {
		if err := joinNetns(pid); err != nil {
			ch <- result{nil, err}
			return
		}
		s, err := dumpSockets()
		ch <- result{s, err}
	}()
	r := <-ch
	return r.s, r.err
}

// joinNetns moves the calling goroutine into the network namespace of pid, for
// good: its thread is never unlocked, so the runtime retires it with the goroutine.
func joinNetns(pid uint32) error {
	runtime.LockOSThread()
	fd, err := unix.Open(fmt.Sprintf("/proc/%d/ns/net", pid), unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(fd) }()
	if err := unix.Setns(fd, unix.CLONE_NEWNET); err != nil {
		return fmt.Errorf("join the workload's network namespace: %w", err)
	}
	return nil
}

// dumpSockets reads the sockets of the calling thread's network namespace.
func dumpSockets() ([]sock, error) {
	fd, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.NETLINK_SOCK_DIAG)
	if err != nil {
		return nil, fmt.Errorf("ask the kernel for sockets: %w", err)
	}
	defer func() { _ = unix.Close(fd) }()
	if err := unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &unix.Timeval{Sec: 5}); err != nil {
		return nil, err
	}
	var out []sock
	for _, proto := range []uint8{unix.IPPROTO_TCP, unix.IPPROTO_UDP} {
		for _, family := range []uint8{unix.AF_INET, unix.AF_INET6} {
			if out, err = dump(fd, family, proto, out); errors.Is(err, unix.ENOENT) {
				return nil, errors.New("the kernel has no socket diagnosis. Load its modules on this machine: sudo modprobe -a inet_diag tcp_diag udp_diag")
			} else if err != nil {
				return nil, fmt.Errorf("read the workload's sockets: %w", err)
			}
		}
	}
	return out, nil
}

func dump(fd int, family, proto uint8, out []sock) ([]sock, error) {
	req := make([]byte, unix.SizeofNlMsghdr+inetDiagReqLen)
	ne := binary.NativeEndian
	ne.PutUint32(req[0:], uint32(len(req))) //nolint:gosec // 72
	ne.PutUint16(req[4:], unix.SOCK_DIAG_BY_FAMILY)
	ne.PutUint16(req[6:], unix.NLM_F_REQUEST|unix.NLM_F_DUMP)
	body := req[unix.SizeofNlMsghdr:]
	body[0], body[1], body[2] = family, proto, 1<<(inetDiagInfo-1)
	states := uint32(1<<tcpEstablished | 1<<tcpCloseWait | 1<<tcpListen)
	if proto == unix.IPPROTO_UDP {
		states = ^uint32(0)
	}
	ne.PutUint32(body[4:], states)
	if err := unix.Sendto(fd, req, 0, &unix.SockaddrNetlink{Family: unix.AF_NETLINK}); err != nil {
		return nil, err
	}
	buf := make([]byte, 64<<10)
	for {
		n, _, err := unix.Recvfrom(fd, buf, 0)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return nil, err
		}
		msgs, err := syscall.ParseNetlinkMessage(buf[:n])
		if err != nil {
			return nil, err
		}
		for _, m := range msgs {
			switch m.Header.Type {
			case unix.NLMSG_DONE:
				return out, nil
			case unix.NLMSG_ERROR:
				if len(m.Data) < 4 {
					return nil, unix.EINVAL
				}
				return nil, unix.Errno(-int32(ne.Uint32(m.Data))) //nolint:gosec // a negated errno
			}
			s, err := parseSock(m.Data, proto == unix.IPPROTO_UDP)
			if err != nil {
				return nil, err
			}
			out = append(out, s)
		}
	}
}

// parseSock reads a struct inet_diag_msg and the tcp_info after it.
func parseSock(b []byte, udp bool) (sock, error) {
	if len(b) < inetDiagMsgLen {
		return sock{}, fmt.Errorf("the kernel sent %d bytes about a socket, want at least %d", len(b), inetDiagMsgLen)
	}
	ne := binary.NativeEndian
	s := sock{udp: udp, listens: !udp && b[1] == tcpListen, hungUp: !udp && b[1] == tcpCloseWait,
		port: binary.BigEndian.Uint16(b[4:]), unread: ne.Uint32(b[56:]), unsent: ne.Uint32(b[60:])}
	const (
		sentAt, recvAt      = int(unsafe.Offsetof(unix.TCPInfo{}.Last_data_sent)), int(unsafe.Offsetof(unix.TCPInfo{}.Last_data_recv))
		receivedAt, bytesAt = int(unsafe.Offsetof(unix.TCPInfo{}.Bytes_received)), int(unsafe.Offsetof(unix.TCPInfo{}.Bytes_sent))
	)
	for b = b[inetDiagMsgLen:]; len(b) >= unix.SizeofRtAttr; {
		l := int(ne.Uint16(b))
		if l < unix.SizeofRtAttr || l > len(b) {
			break
		}
		if v := b[unix.SizeofRtAttr:l]; ne.Uint16(b[2:]) == inetDiagInfo && len(v) >= bytesAt+8 { // since Linux 4.19
			s.lastSent, s.lastRecv = time.Duration(ne.Uint32(v[sentAt:]))*time.Millisecond, time.Duration(ne.Uint32(v[recvAt:]))*time.Millisecond
			if s.sent, s.received = ne.Uint64(v[bytesAt:]), ne.Uint64(v[receivedAt:]); s.hungUp && s.received > 0 {
				s.received-- // the kernel counts the end of the stream as a byte
			}
		}
		b = b[min(len(b), (l+unix.NLA_ALIGNTO-1)&^(unix.NLA_ALIGNTO-1)):]
	}
	return s, nil
}
