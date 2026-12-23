package pitr

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lu2000luk/kild/core/backup"
)

// piece is one archived run of log. Its object's name holds all there is to
// know, so listing an archive rebuilds the index and no row exists per piece.
type piece struct {
	Start, End LSN
	// Clock is a moment of the database's clock: every commit acknowledged
	// before it lies before End. Zero: the piece claims nothing.
	Clock time.Time
	// Pos is a position that was reached before Clock: every byte before it was
	// written before that moment. A restore uses it to prove that it is complete.
	Pos  LSN
	Tli  uint32
	Key  string
	Size int64
	// Parent marks a timeline history file instead: Tli began at Start, from Parent.
	Parent uint32
}

// key is <prefix>/wal/<timeline>/<start>-<end>-<pos>-<unix ms>.kbk. Fixed-width hex
// keeps the listing in log order. A history file is <prefix>/wal/<timeline>/history-<parent>-<start>.kbk.
func (p piece) key(prefix string, tli uint32) string {
	if p.Parent != 0 {
		return fmt.Sprintf("%shistory-%08x-%016x.kbk", walPrefix(prefix, tli), p.Parent, uint64(p.Start))
	}
	ms := int64(0)
	if !p.Clock.IsZero() {
		ms = p.Clock.UnixMilli() // rounds down: never claims more than was read
	}
	return fmt.Sprintf("%s%016x-%016x-%016x-%d.kbk", walPrefix(prefix, tli), uint64(p.Start), uint64(p.End), uint64(p.Pos), ms)
}

func walPrefix(prefix string, tli uint32) string { return fmt.Sprintf("%s/wal/%08x/", prefix, tli) }

func parsePiece(o backup.ObjectInfo) (piece, bool) {
	dir, file := path.Split(o.Key)
	name, ok := strings.CutSuffix(file, ".kbk")
	f := strings.Split(name, "-")
	tli, err := strconv.ParseUint(path.Base(dir), 16, 32)
	if ok && err == nil && len(f) == 3 && f[0] == "history" && len(f[1]) == 8 && len(f[2]) == 16 {
		parent, err1 := strconv.ParseUint(f[1], 16, 32)
		at, err2 := strconv.ParseUint(f[2], 16, 64)
		return piece{Tli: uint32(tli), Parent: uint32(parent), Start: LSN(at), End: LSN(at), Key: o.Key, Size: o.Size}, errors.Join(err1, err2) == nil && parent > 0
	}
	if !ok || err != nil || len(f) != 4 || len(f[0]) != 16 || len(f[1]) != 16 || len(f[2]) != 16 {
		return piece{}, false
	}
	s, err1 := strconv.ParseUint(f[0], 16, 64)
	e, err2 := strconv.ParseUint(f[1], 16, 64)
	pos, err3 := strconv.ParseUint(f[2], 16, 64)
	ms, err4 := strconv.ParseInt(f[3], 10, 64)
	if errors.Join(err1, err2, err3, err4) != nil || e <= s {
		return piece{}, false
	}
	p := piece{Start: LSN(s), End: LSN(e), Pos: LSN(pos), Tli: uint32(tli), Key: o.Key, Size: o.Size}
	if ms > 0 {
		p.Clock = time.UnixMilli(ms).UTC()
	}
	return p, true
}

// listPieces is everything of c at its destination, of every timeline: also
// history files, and what a failover left behind (see Chain.live).
func listPieces(ctx context.Context, dst backup.Destination, c *Chain) ([]piece, error) {
	objs, err := dst.List(ctx, c.Prefix+"/wal/")
	if err != nil {
		return nil, err
	}
	out := make([]piece, 0, len(objs))
	for _, o := range objs {
		if p, ok := parsePiece(o); ok {
			out = append(out, p)
		}
	}
	return out, nil
}

// run is the unbroken run of pieces from a position on. Pieces may overlap (an
// upload that finished after Kild gave up on it): the bytes are the same, so
// the one reaching furthest is taken.
//
// hole is true when pieces after the end of the run exist: log is missing.
func run(pieces []piece, from LSN) (out []piece, end LSN, hole bool) {
	sorted := slices.Clone(pieces)
	slices.SortFunc(sorted, func(a, b piece) int {
		if a.Start != b.Start {
			return cmpLSN(a.Start, b.Start)
		}
		return cmpLSN(a.End, b.End)
	})
	pos, i := from, 0
	for {
		best := piece{}
		for ; i < len(sorted) && sorted[i].Start <= pos; i++ {
			if sorted[i].End > pos && sorted[i].End > best.End {
				best = sorted[i]
			}
		}
		if best.End == 0 {
			return out, pos, i < len(sorted)
		}
		out, pos = append(out, best), best.End
	}
}

func cmpLSN(a, b LSN) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// writeSegments joins pieces (an unbroken run holding from) into whole segment
// files, byte for byte, as a tar stream. The end of the last segment is filled
// with zeros, which Postgres reads as the end of the log. The segment a timeline
// began in holds the end of the one before too, and has the new one's name: a
// recovery along both looks for that first (XLogFileReadAnyTLI). It returns the
// last segment's name.
func writeSegments(w io.Writer, seg int64, from LSN, pieces []piece, open func(piece) (io.ReadCloser, error), progress func(piece)) (last string, err error) {
	from = from.segStart(seg)
	tw := tar.NewWriter(w)
	pos := from
	for i, p := range pieces {
		if p.Start > pos || p.End <= pos {
			return "", fmt.Errorf("the archive's pieces do not join at %s (next: %s to %s)", pos, p.Start, p.End)
		}
		rc, err := open(p)
		if err != nil {
			return "", err
		}
		err = func() error {
			defer func() { _ = rc.Close() }()
			if _, err := io.CopyN(io.Discard, rc, int64(pos-p.Start)); err != nil {
				return short(p, err)
			}
			for pos < p.End {
				if pos == pos.segStart(seg) {
					tli := p.Tli
					for _, q := range pieces[i:] {
						if q.Start < pos+LSN(seg) {
							tli = q.Tli
						}
					}
					last = segmentName(tli, pos, seg)
					if err := tw.WriteHeader(&tar.Header{Name: last, Mode: 0o600, Size: seg, Format: tar.FormatUSTAR}); err != nil {
						return err
					}
				}
				n := min(int64(p.End-pos), int64(pos.segStart(seg))+seg-int64(pos))
				if _, err := io.CopyN(tw, rc, n); err != nil {
					return short(p, err)
				}
				pos += LSN(n)
			}
			// Reading to the end checks the object's checksum, and nothing may follow.
			if n, err := io.Copy(io.Discard, rc); err != nil {
				return err
			} else if n > 0 {
				return fmt.Errorf("piece %s holds %d bytes more than its name says", p.Key, n)
			}
			return nil
		}()
		if err != nil {
			return "", err
		}
		progress(p)
	}
	if rest := int64(pos) % seg; rest != 0 {
		if _, err := io.CopyN(tw, zeros{}, seg-rest); err != nil {
			return "", err
		}
	}
	return last, tw.Close()
}

func short(p piece, err error) error {
	if errors.Is(err, io.EOF) {
		return backup.NewProblem("archive_damaged", "A piece of the archive is too short", fmt.Sprintf("%s should hold the log from %s to %s and ends before that.", p.Key, p.Start, p.End),
			"Restore to a moment before "+p.Clock.UTC().Format(time.RFC3339)+", and test the destination (kild backup destinations test <name>).", err)
	}
	return err
}

type zeros struct{}

func (zeros) Read(b []byte) (int, error) { clear(b); return len(b), nil }
