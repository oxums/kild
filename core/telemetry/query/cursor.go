package query

import (
	"errors"
	"strconv"
	"strings"
)

// Cursor is a SearchLogs keyset position (proto/kild/telemetry/v1): the time
// of the last record returned, and how many records at exactly that time were
// returned so far, in the store's tie order.
type Cursor struct {
	TimeNs int64
	N      int
}

// ErrCursor is returned for a cursor no store issued.
var ErrCursor = errors.New("cursor is not one this store issued; start again without a cursor")

// String encodes the cursor ("" for the zero cursor).
func (c Cursor) String() string {
	if c == (Cursor{}) {
		return ""
	}
	return "k1." + strconv.FormatInt(c.TimeNs, 36) + "." + strconv.Itoa(c.N)
}

// ParseCursor decodes a cursor; "" is the start.
func ParseCursor(s string) (Cursor, error) {
	if s == "" {
		return Cursor{}, nil
	}
	parts := strings.Split(s, ".")
	if len(parts) != 3 || parts[0] != "k1" {
		return Cursor{}, ErrCursor
	}
	t, err1 := strconv.ParseInt(parts[1], 36, 64)
	n, err2 := strconv.Atoi(parts[2])
	if err1 != nil || err2 != nil || n < 1 {
		return Cursor{}, ErrCursor
	}
	return Cursor{TimeNs: t, N: n}, nil
}

// Next is the cursor after a page whose records had the times given (in
// result order), continuing from c.
func (c Cursor) Next(times []int64) Cursor {
	if len(times) == 0 {
		return c
	}
	last := times[len(times)-1]
	n := 0
	for i := len(times) - 1; i >= 0 && times[i] == last; i-- {
		n++
	}
	if c.N > 0 && c.TimeNs == last {
		n += c.N
	}
	return Cursor{TimeNs: last, N: n}
}

// After drops what precedes the cursor from records in result order
// (descending time unless ascending), given each record's time.
func After[T any](recs []T, c Cursor, ascending bool, timeNs func(T) int64) []T {
	if c.N == 0 {
		return recs
	}
	i, skipped := 0, 0
	for ; i < len(recs); i++ {
		t := timeNs(recs[i])
		if (!ascending && t > c.TimeNs) || (ascending && t < c.TimeNs) {
			continue
		}
		if t == c.TimeNs && skipped < c.N {
			skipped++
			continue
		}
		break
	}
	return recs[i:]
}
