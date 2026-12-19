package router

import (
	"strconv"
	"time"
)

// ServerTimingHeader is the W3C Server Timing response header (D168). Every
// Kild hop adds its own entry with Header.Add, never Set, so a function's or
// app's own entries and the other hops' stay.
const ServerTimingHeader = "Server-Timing"

// ServerTiming is one entry: name;dur=<ms>, to 0.1 ms. Only a fixed name
// and a duration, so no host, id or address reaches visitors.
func ServerTiming(name string, d time.Duration) string {
	return name + ";dur=" + strconv.FormatFloat(float64(d.Microseconds())/1000, 'f', 1, 64)
}
