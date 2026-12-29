package buildnodes

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"connectrpc.com/connect"

	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
)

// source is what a build is made from, packed once for every machine that tries it.
type source struct {
	path, digest string
	size         int64
	checkout     bool // of a repository
}

// lookEvery is how much is written between two looks at the free space.
const lookEvery = 64 << 20

// pack has the server's own builder fetch and pack the source of j: a machine
// gets the files and never a login of the repository.
func (j *Job) pack(ctx context.Context, m *Manager, say func(string)) error {
	from := j.Request.GetSource()
	if j.src != nil || from.GetKind() == nil {
		return nil
	}
	failed := func(err error) error {
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("the source could not be written to %s on the server, so nothing was built: %w", m.o.Dir, err))
	}
	if err := os.MkdirAll(m.o.Dir, 0o700); err != nil {
		return failed(err)
	}
	if err := m.room(m.o.Dir); err != nil {
		return err
	}
	f, err := os.CreateTemp(m.o.Dir, "source-") // for this user alone
	if err != nil {
		return failed(err)
	}
	s := &source{path: f.Name(), checkout: from.GetGit() != nil}
	defer func() {
		_ = f.Close()
		if j.src != s {
			s.remove()
		}
	}()
	stream, err := j.Builder.PackSource(ctx, connect.NewRequest(&builderv1.PackSourceRequest{Source: from}))
	if err != nil {
		return err
	}
	defer func() { _ = stream.Close() }()
	sum, looked := sha256.New(), int64(0)
	for stream.Receive() {
		if l := stream.Msg().GetLog(); l != nil {
			say(l.GetText())
		}
		data := stream.Msg().GetData()
		if _, err := io.MultiWriter(f, sum).Write(data); err != nil {
			return failed(err)
		}
		if s.size += int64(len(data)); s.size-looked >= lookEvery {
			looked = s.size
			if err := m.room(m.o.Dir); err != nil {
				return err
			}
		}
	}
	if err := stream.Err(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return failed(err)
	}
	s.digest = "sha256:" + hex.EncodeToString(sum.Sum(nil))
	j.src = s
	return nil
}

func (s *source) remove() {
	if s != nil {
		_ = os.Remove(s.path) // New deletes what is still there
	}
}

func (s *source) serve(w http.ResponseWriter, r *http.Request) {
	f, err := os.Open(s.path)
	if err != nil {
		http.Error(w, "the server does not have the source of this build any more", http.StatusGone)
		return
	}
	defer func() { _ = f.Close() }()
	w.Header().Set("Content-Type", "application/gzip")
	http.ServeContent(w, r, "", time.Time{}, f)
}
