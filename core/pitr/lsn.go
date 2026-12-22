package pitr

import (
	"encoding/binary"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// LSN is a position in the write-ahead log.
type LSN uint64

// String is Postgres' own form, 16/B374D848.
func (l LSN) String() string { return fmt.Sprintf("%X/%X", uint32(l>>32), uint32(l)) }

// MarshalText and UnmarshalText keep records readable (and JSON numbers exact).
func (l LSN) MarshalText() ([]byte, error)        { return []byte(l.String()), nil }
func (l *LSN) UnmarshalText(b []byte) (err error) { *l, err = parseLSN(string(b)); return err }

// parseLSN reads 16/B374D848. Postgres 19 pads the second half to 8 digits:
// compare numbers, never text.
func parseLSN(s string) (LSN, error) {
	hi, lo, ok := strings.Cut(strings.TrimSpace(s), "/")
	h, err1 := strconv.ParseUint(hi, 16, 32)
	l, err2 := strconv.ParseUint(lo, 16, 32)
	if !ok || err1 != nil || err2 != nil {
		return 0, fmt.Errorf("%q is not a log position (like 16/B374D848)", s)
	}
	return LSN(h<<32 | l), nil
}

// segStart is the start of the segment holding l.
func (l LSN) segStart(seg int64) LSN { return l - l%LSN(seg) }

// recordEnd undoes what Postgres adds to the end of the log when the last
// record filled its page: it then names the first byte after the next page's
// header (24 bytes, 40 on a segment's first page), which nothing has written yet.
func (l LSN) recordEnd(page, seg int64) LSN {
	if page <= 0 {
		page = 8192
	}
	if o := l % LSN(page); o == 24 || o == 40 && l-o == l.segStart(seg) {
		return l - o
	}
	return l
}

// segmentName is the file name of the segment starting at l.
func segmentName(tli uint32, l LSN, seg int64) string {
	n, per := uint64(l)/uint64(seg), uint64(1<<32)/uint64(seg)
	return fmt.Sprintf("%08X%08X%08X", tli, n/per, n%per)
}

// The streaming replication messages inside CopyData
// (postgresql.org/docs/current/protocol-replication.html).

var pgEpoch = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)

type walMsg struct {
	keepalive bool
	reply     bool // keepalive: the server wants a status now
	start     LSN  // data: position of its first byte
	data      []byte
}

var errWire = errors.New("the database sent a replication message Kild does not understand")

func parseWAL(b []byte) (walMsg, error) {
	switch {
	case len(b) >= 25 && b[0] == 'w':
		return walMsg{start: LSN(binary.BigEndian.Uint64(b[1:])), data: b[25:]}, nil
	case len(b) == 18 && b[0] == 'k':
		return walMsg{keepalive: true, reply: b[17] == 1}, nil
	}
	return walMsg{}, errWire
}

// status is a Standby Status Update. flush 0 means "no news": Postgres then
// neither moves the slot nor, when it shuts down, waits for a flush position
// that only comes with the next upload (it falls back to write). pglogrepl's
// encoder replaces a zero flush with the write position, which would confirm
// log that was never archived, so Kild writes the message itself.
func status(write, flush LSN, now time.Time) []byte {
	b := make([]byte, 34)
	b[0] = 'r'
	binary.BigEndian.PutUint64(b[1:], uint64(write))
	binary.BigEndian.PutUint64(b[9:], uint64(flush))
	binary.BigEndian.PutUint64(b[17:], 0) // apply: nothing is applied
	binary.BigEndian.PutUint64(b[25:], uint64(now.Sub(pgEpoch).Microseconds()))
	return b
}
