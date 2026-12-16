package tmpl

import (
	"bufio"
	"io"
	"os"
	"time"

	ingressv1 "github.com/lu2000luk/kild/gen/kild/ingress/v1"
)

// tail follows the router's access log file from its end, handing every
// parsed line to record. It reopens the file when it is replaced or
// truncated (log rotation).
func tail(path string, every time.Duration, stop <-chan struct{}, parse func([]byte) *ingressv1.AccessLogEntry, record func(*ingressv1.AccessLogEntry)) {
	var f *os.File
	var r *bufio.Reader
	var off int64
	defer func() {
		if f != nil {
			_ = f.Close()
		}
	}()
	for {
		select {
		case <-stop:
			return
		case <-time.After(every):
		}
		st, err := os.Stat(path)
		if err != nil {
			continue
		}
		if f != nil {
			if fs, err := f.Stat(); err != nil || !os.SameFile(fs, st) || st.Size() < off {
				_ = f.Close()
				f, off = nil, 0
			}
		}
		if f == nil {
			if f, err = os.Open(path); err != nil {
				f = nil
				continue
			}
			if off == 0 && st.Size() > 0 && r == nil { // first open: start at the end, old lines are history
				off, _ = f.Seek(0, io.SeekEnd)
			}
			r = bufio.NewReaderSize(f, 64<<10)
		}
		for {
			line, err := r.ReadBytes('\n')
			if err != nil { // a partial line waits for the rest
				if len(line) > 0 {
					_, _ = f.Seek(off, io.SeekStart)
					r.Reset(f)
				}
				break
			}
			off += int64(len(line))
			if e := parse(line); e != nil {
				record(e)
			}
		}
	}
}
