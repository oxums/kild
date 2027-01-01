package container

import (
	"strings"
	"testing"
	"time"
)

// What may be held (busy) and what wakes it (anyWaiting), socket by socket.
func TestSocketsAtRest(t *testing.T) {
	const s, m = time.Second, time.Minute
	in := func(c sock) []sock { return []sock{{listens: true, port: 80}, c} }
	for name, c := range map[string]struct {
		socks  []sock
		busy   string // "": at rest
		wanted bool
	}{
		"nothing open":                  {nil, "", false},
		"it listens":                    {[]sock{{listens: true, port: 80}}, "", false},
		"a new connection":              {[]sock{{listens: true, port: 80, unread: 1}}, "new connection", true},
		"an answered keep-alive":        {in(sock{port: 80, lastSent: m, lastRecv: m}), "", false},
		"answered long after":           {in(sock{port: 80, lastSent: m, lastRecv: 2 * m}), "", false},
		"a slow request":                {in(sock{port: 80, lastSent: 5 * m, lastRecv: m}), "no answer yet", false},
		"the first one, in one tick":    {in(sock{port: 80, lastSent: m, lastRecv: m, received: 90}), "no answer yet", false},
		"used just now":                 {in(sock{port: 80, lastSent: s / 2, lastRecv: m}), "was used", false},
		"a request nobody read":         {in(sock{port: 80, unread: 90, lastSent: m, lastRecv: m}), "data waits", true},
		"an answer half sent":           {in(sock{port: 80, unsent: 4096, lastSent: m, lastRecv: 2 * m}), "still sends", false},
		"it asks a database":            {[]sock{{port: 40000, lastSent: m, lastRecv: 2 * m, received: 90}}, "", false},
		"it asked a moment ago":         {[]sock{{port: 40000, lastSent: s / 2, lastRecv: s / 2}}, "", false},
		"it asks right now":             {[]sock{{port: 40000, lastSent: s / 20, lastRecv: m}}, "was used", false},
		"the database answered last":    {[]sock{{port: 40000, lastSent: 2 * m, lastRecv: m}}, "", false},
		"the database's answer came":    {[]sock{{port: 40000, unread: 12, lastSent: m, lastRecv: m}}, "data waits", true},
		"the database hung up":          {[]sock{{port: 40000, unread: 1, hungUp: true, lastSent: m, lastRecv: m}}, "", false},
		"it hung up after a goodbye":    {in(sock{port: 80, unread: 32, hungUp: true, lastSent: m, lastRecv: m}), "", false},
		"a UDP port nobody wrote to":    {[]sock{{udp: true, port: 53}}, "", false},
		"a packet on a UDP port":        {[]sock{{udp: true, port: 53, unread: 768}}, "data waits", true},
		"UDP on the port of a TCP one ": {[]sock{{listens: true, port: 53}, {udp: true, port: 53}}, "", false},
	} {
		got := busy(c.socks, s)
		if (got == "") != (c.busy == "") || !strings.Contains(got, c.busy) {
			t.Errorf("%s: busy says %q, want %q", name, got, c.busy)
		}
		if anyWaiting(c.socks) != c.wanted {
			t.Errorf("%s: wanted is %v", name, !c.wanted)
		}
	}
}
