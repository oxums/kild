package ql

import (
	"math"
	"strings"
)

// Unit is a value's unit: a dimension, the factor to its base unit, and for
// rates the length of the "per" unit in seconds.
type Unit struct {
	Dim  string  // time, bytes, ratio, cores, count, or "" (unknown)
	F    float64 // value × F = value in the dimension's base (s, B, 1)
	Name string  // as written: ms, GiB, %, requests…
	Per  float64 // seconds in the per-unit of a rate (1 for /s); 0: not a rate
	PerN string  // s, min, h, d
}

// String is the unit as shown: "ms", "requests/s", "B/s".
func (u Unit) String() string {
	if u.Per == 0 {
		return u.Name
	}
	n := u.Name
	if n == "" || n == "1" {
		n = "1"
	}
	return n + "/" + u.PerN
}

var units = map[string]Unit{
	"ms": {Dim: "time", F: 0.001}, "s": {Dim: "time", F: 1}, "min": {Dim: "time", F: 60}, "h": {Dim: "time", F: 3600}, "d": {Dim: "time", F: 86400},
	"B": {Dim: "bytes", F: 1}, "kB": {Dim: "bytes", F: 1e3}, "MB": {Dim: "bytes", F: 1e6}, "GB": {Dim: "bytes", F: 1e9}, "TB": {Dim: "bytes", F: 1e12},
	"KiB": {Dim: "bytes", F: 1 << 10}, "MiB": {Dim: "bytes", F: 1 << 20}, "GiB": {Dim: "bytes", F: 1 << 30}, "TiB": {Dim: "bytes", F: 1 << 40},
	"%": {Dim: "ratio", F: 0.01}, "1": {Dim: "ratio", F: 1},
	"cores": {Dim: "cores", F: 1},
}

// misspelt units and what to write instead.
var unitHints = map[string]string{"m": "min", "sec": "s", "secs": "s", "mins": "min", "hr": "h", "hrs": "h", "hours": "h", "days": "d", "us": "ms", "µs": "ms", "ns": "ms",
	"kb": "kB", "KB": "kB", "mb": "MB", "gb": "GB", "kib": "KiB", "mib": "MiB", "gib": "GiB", "b": "B", "bytes": "B", "pct": "%", "percent": "%"}

// lookupUnit finds a unit by its written name.
func lookupUnit(name string) (Unit, bool) {
	u, ok := units[name]
	if !ok {
		return Unit{}, false
	}
	u.Name = name
	return u, true
}

// countUnit is the unit of counted events ("requests", "lines").
func countUnit(what string) Unit { return Unit{Dim: "count", F: 1, Name: what} }

// maxDurationMs is a hundred years: nothing is older, and far longer ones do not fit the time of a store.
const maxDurationMs = 100 * 365 * 24 * 3600 * 1000

// durationMs reads "30s", "5min", "1h", "2d" as milliseconds.
func durationMs(s string) (int64, string, bool) {
	i := 0
	for i < len(s) && (s[i] >= '0' && s[i] <= '9' || s[i] == '.') {
		i++
	}
	if i == 0 {
		return 0, "", false
	}
	n, err := parseNum(s[:i])
	u, ok := units[s[i:]]
	ms := math.Round(n * u.F * 1000)
	if err != nil || !ok || u.Dim != "time" || ms > maxDurationMs {
		return 0, s[i:], false
	}
	return int64(ms), s[i:], true
}

// unitMs is one of a time unit, in ms.
func unitMs(name string) int64 { return int64(units[name].F * 1000) }

// convert turns v from one unit into another of the same dimension.
func convert(v float64, from, to Unit) float64 { return v * from.F / to.F }

// sameDim reports whether two units can be added or converted.
func sameDim(a, b Unit) bool { return a.Dim != "" && a.Dim == b.Dim && a.Per == b.Per }

// rateUnit is u per the given period (1 s, 3600 s…).
func rateUnit(u Unit, perSec float64, perName string) Unit {
	u.Per, u.PerN = perSec, perName
	return u
}

// unitNames lists every unit, for errors and autocomplete.
func unitNames() []string {
	return []string{"ms", "s", "min", "h", "d", "B", "kB", "MB", "GB", "TB", "KiB", "MiB", "GiB", "TiB", "%"}
}

// suggestUnit names the unit someone probably meant.
func suggestUnit(s string) string {
	if h, ok := unitHints[s]; ok {
		return h
	}
	if _, ok := units[strings.ToUpper(s)]; ok {
		return strings.ToUpper(s)
	}
	return ""
}
