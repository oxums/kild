package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/config"
)

// runLogs keeps one text log per backup or restore run under
// <data dir>/backup-logs/<id>.log: what GET /v1/backups/{id}/logs streams.
// Files survive restarts and are removed with their backup.
type runLogs struct {
	dir string
	max func() int
	mu  sync.Mutex
}

func newRunLogs(dataDir string, max func() int) *runLogs {
	dir := ""
	if dataDir != "" {
		dir = filepath.Join(dataDir, "backup-logs")
	}
	return &runLogs{dir: dir, max: max}
}

func (l *runLogs) path(id string) string { return filepath.Join(l.dir, safeKey(id)+".log") }

// Printf appends a timestamped line to a run's log.
func (l *runLogs) Printf(id, format string, a ...any) {
	if l.dir == "" {
		return
	}
	line := time.Now().UTC().Format("2006-01-02 15:04:05") + "  " + strings.TrimRight(fmt.Sprintf(format, a...), "\n") + "\n"
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := os.MkdirAll(l.dir, 0o700); err != nil {
		return
	}
	p := l.path(id)
	if st, err := os.Stat(p); err == nil && st.Size() > int64(l.max()) {
		return // over backup.logs.max_bytes: later lines are dropped
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	_, _ = f.WriteString(line)
	_ = f.Close()
}

// Line returns a logger for one run, for command output.
func (l *runLogs) Line(id, prefix string) func(string) {
	return func(s string) { l.Printf(id, "%s%s", prefix, s) }
}

func (l *runLogs) Remove(id string) {
	if l.dir != "" {
		_ = os.Remove(l.path(id))
	}
}

// Stream copies a run's log to w. With follow, it keeps reading new lines
// until running() reports the run finished (then drains what is left) or ctx ends.
func (l *runLogs) Stream(ctx context.Context, id string, follow bool, running func() bool, poll time.Duration, w io.Writer) error {
	flush := func() {
		if f, ok := w.(interface{ Flush() }); ok {
			f.Flush()
		}
	}
	var off int64
	for {
		live := follow && running()
		f, err := os.Open(l.path(id))
		if err == nil {
			_, _ = f.Seek(off, io.SeekStart)
			n, cerr := io.Copy(w, f)
			_ = f.Close()
			off += n
			if cerr != nil {
				return cerr
			}
			if n > 0 {
				flush()
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if !live {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(poll):
		}
	}
}

// StreamLog writes a run's log to w; with follow it keeps streaming new
// lines while running() reports the run is still going.
func (s *Service) StreamLog(ctx context.Context, id string, follow bool, running func() bool, w io.Writer) error {
	return s.logs.Stream(ctx, id, follow, running, setPoll.Get(s.cfg, config.Instance), w)
}
