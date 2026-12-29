package bk

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"connectrpc.com/connect"

	builderv1 "github.com/lu2000luk/kild/gen/kild/builder/v1"
)

// PackSource fetches a source here and sends it packed, for a build on another
// machine (D412). That one needs no git then, reaches a repository only this
// server reaches, and never sees a login of it.
func (b *Builder) PackSource(ctx context.Context, req *connect.Request[builderv1.PackSourceRequest], stream *connect.ServerStream[builderv1.PackSourceResponse]) error {
	src := &builderv1.Source{Kind: req.Msg.GetSource().GetKind()} // which folder of it is built is up to the build
	if p, msg := ValidateSource(b.Conf(), src); p != "" {
		return connect.NewError(connect.CodeInvalidArgument, errors.New(p+": "+msg))
	}
	dir, done, err := b.scratch("builds")
	if err != nil {
		return connect.NewError(connect.CodeUnavailable, err)
	}
	defer done()
	co, err := Fetch(ctx, b.Conf(), src, filepath.Join(dir, "src"), func(l string) {
		_ = stream.Send(&builderv1.PackSourceResponse{Part: &builderv1.PackSourceResponse_Log{Log: &builderv1.BuildLog{Text: l, Stream: "stdout"}}}) // the next part says that nobody listens
	})
	if err != nil {
		return wrap(ctx, connect.CodeFailedPrecondition, err)
	}
	out := bufio.NewWriterSize(packed{stream}, 256<<10)
	if err := pack(co.Dir, out); err != nil {
		return wrap(ctx, connect.CodeInternal, fmt.Errorf("pack the source: %w", err))
	}
	return out.Flush()
}

type packed struct {
	stream *connect.ServerStream[builderv1.PackSourceResponse]
}

func (p packed) Write(b []byte) (int, error) {
	if err := p.stream.Send(&builderv1.PackSourceResponse{Part: &builderv1.PackSourceResponse_Data{Data: b}}); err != nil {
		return 0, err
	}
	return len(b), nil
}

// pack writes the files, folders and links below dir as a .tar.gz, with what git
// knows of them: whether one can be run. Links are written as they are.
func pack(dir string, w io.Writer) error {
	root, err := os.OpenRoot(dir) // a file that is a link by now is not followed
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	gz, _ := gzip.NewWriterLevel(w, gzip.BestSpeed)
	tw := tar.NewWriter(gz)
	err = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || p == dir {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		h := &tar.Header{Name: filepath.ToSlash(rel), Mode: 0o644, Format: tar.FormatPAX}
		switch {
		case d.IsDir():
			h.Typeflag, h.Mode = tar.TypeDir, 0o755
			return tw.WriteHeader(h)
		case d.Type()&os.ModeSymlink != 0:
			h.Typeflag = tar.TypeSymlink
			if h.Linkname, err = os.Readlink(p); err != nil {
				return err
			}
			return tw.WriteHeader(h)
		case !d.Type().IsRegular():
			return nil // git has none
		}
		f, err := root.Open(rel)
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		st, err := f.Stat()
		if err != nil {
			return err
		}
		if h.Typeflag, h.Size = tar.TypeReg, st.Size(); st.Mode()&0o111 != 0 {
			h.Mode = 0o755
		}
		if err := tw.WriteHeader(h); err != nil {
			return err
		}
		_, err = io.CopyN(tw, f, h.Size)
		return err
	})
	return errors.Join(err, tw.Close(), gz.Close())
}
