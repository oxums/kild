package container

import (
	"fmt"
	"slices"
	"time"
)

// sock is one socket of a workload as the kernel sees it. The kernel goes on
// answering for a program that stands still: it takes new connections, keeps
// what arrives, and answers keepalives.
type sock struct {
	udp      bool
	listens  bool
	hungUp   bool   // the far end closed it
	port     uint16 // on the workload's side
	unread   uint32 // bytes; connections nobody accepted yet when it listens
	unsent   uint32 // bytes the far end did not confirm
	lastSent time.Duration
	lastRecv time.Duration // since data last went out and came in (TCP); a keepalive is no data
	sent     uint64
	received uint64 // bytes of data so far (TCP)
}

// waiting: something reached a program that stands still. A far end that hangs
// up does not count, nor its goodbye before that (TLS).
func (s sock) waiting() bool { return s.unread > 0 && !s.hungUp }

// busy says why a program with these sockets may not be held now ("": it may).
// Somebody would wait for an answer without anything new to wake it: held is
// only what has nothing to read, and has said the last word to whoever
// connected to it. A reply it waits for itself wakes it when it comes, so a
// connection of its own has to be quiet for a tenth of the time only.
//
// shortcut: a request that comes in the same clock tick of the kernel (1 to
// 10 ms) as the answer before it, on the same connection, looks answered, and
// counts as that once it takes longer than quiet. The other way round, a caller
// may have the last word though it waits for nothing (WINDOW_UPDATE of HTTP/2,
// COM_STMT_CLOSE of MySQL), and the program is then never at rest. Better would
// be a program in the kernel that follows each connection.
func busy(socks []sock, quiet time.Duration) string {
	listens := map[uint16]bool{}
	for _, s := range socks {
		listens[s.port] = listens[s.port] || s.listens
	}
	for _, s := range socks {
		called, quiet := listens[s.port], quiet
		if !called {
			quiet /= 10
		}
		switch {
		case s.waiting() && s.listens:
			return fmt.Sprintf("a new connection waits on port %d", s.port)
		case s.waiting():
			return fmt.Sprintf("data waits to be read on port %d", s.port)
		case s.udp || s.listens:
		case s.unsent > 0:
			return fmt.Sprintf("it still sends on port %d", s.port)
		case called && (s.lastRecv < s.lastSent || s.received > 0 && s.sent == 0): // a new connection has both times from the start
			return fmt.Sprintf("a request on port %d has no answer yet", s.port)
		case min(s.lastSent, s.lastRecv) < quiet:
			return fmt.Sprintf("a connection on port %d was used %s ago", s.port, min(s.lastSent, s.lastRecv))
		}
	}
	return ""
}

func anyWaiting(socks []sock) bool { return slices.ContainsFunc(socks, sock.waiting) }
