package blobs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"connectrpc.com/connect"

	buildcachev1 "github.com/lu2000luk/kild/gen/kild/buildcache/v1"
)

// Backend is where a component keeps tool cache blobs.
type Backend interface {
	Stat(k *buildcachev1.BlobKey) (*buildcachev1.BlobStatResponse, error)
	Open(k *buildcachev1.BlobKey) (*buildcachev1.BlobInfo, io.ReadCloser, error)
	Put(h *buildcachev1.BlobPutHeader, body io.Reader, limit uint64) (*buildcachev1.BlobInfo, error)
	Delete(k *buildcachev1.BlobKey, maxBytes uint64, maxAge time.Duration) (*buildcachev1.BlobDeleteResponse, error)
}

// Open is Backend.Open on the disk store.
func (s *Store) Open(k *buildcachev1.BlobKey) (*buildcachev1.BlobInfo, io.ReadCloser, error) {
	r, err := s.Get(k)
	if err != nil {
		return nil, nil, err
	}
	return r.Info, r, nil
}

// chunk is the size of each streamed message (connect's default limit is 4 MiB).
const chunk = 256 << 10

// Code maps a backend error to a connect error.
func Code(err error) error {
	var ce *connect.Error
	switch {
	case err == nil:
		return nil
	case errors.As(err, &ce):
		return err
	case errors.Is(err, ErrNotFound):
		return connect.NewError(connect.CodeNotFound, err)
	case errors.Is(err, ErrInvalid):
		return connect.NewError(connect.CodeInvalidArgument, err)
	case errors.Is(err, ErrTooLarge):
		return connect.NewError(connect.CodeResourceExhausted, err)
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return connect.NewError(connect.CodeCanceled, err)
	}
	return connect.NewError(connect.CodeInternal, err)
}

// Stat serves BlobStat.
func Stat(b Backend, req *connect.Request[buildcachev1.BlobStatRequest]) (*connect.Response[buildcachev1.BlobStatResponse], error) {
	res, err := b.Stat(req.Msg.GetKey())
	if err != nil {
		return nil, Code(err)
	}
	return connect.NewResponse(res), nil
}

// Get serves BlobGet: the info, then the body in chunks.
func Get(ctx context.Context, b Backend, req *connect.Request[buildcachev1.BlobGetRequest], stream *connect.ServerStream[buildcachev1.BlobGetResponse]) error {
	in, body, err := b.Open(req.Msg.GetKey())
	if err != nil {
		return Code(err)
	}
	defer func() { _ = body.Close() }()
	if err := stream.Send(&buildcachev1.BlobGetResponse{Part: &buildcachev1.BlobGetResponse_Info{Info: in}}); err != nil {
		return err
	}
	buf := make([]byte, chunk)
	for {
		if err := ctx.Err(); err != nil {
			return Code(err)
		}
		n, err := io.ReadFull(body, buf)
		if n > 0 {
			if serr := stream.Send(&buildcachev1.BlobGetResponse{Part: &buildcachev1.BlobGetResponse_Chunk{Chunk: buf[:n]}}); serr != nil {
				return serr
			}
		}
		switch {
		case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
			return nil
		case err != nil:
			return Code(err) // the backend's integrity check at the end, or a read error
		}
	}
}

// putBody turns the client stream after the header into a reader.
type putBody struct {
	s   *connect.ClientStream[buildcachev1.BlobPutRequest]
	buf []byte
}

func (p *putBody) Read(b []byte) (int, error) {
	for len(p.buf) == 0 {
		if !p.s.Receive() {
			if err := p.s.Err(); err != nil {
				return 0, err
			}
			return 0, io.EOF
		}
		c, ok := p.s.Msg().Part.(*buildcachev1.BlobPutRequest_Chunk)
		if !ok {
			return 0, fmt.Errorf("%w: a second header in one upload", ErrInvalid)
		}
		p.buf = c.Chunk
	}
	n := copy(b, p.buf)
	p.buf = p.buf[n:]
	return n, nil
}

// Put serves BlobPut; limit is the component's own largest blob (0: none),
// lowered by the header's max_bytes.
func Put(b Backend, stream *connect.ClientStream[buildcachev1.BlobPutRequest], limit uint64) (*connect.Response[buildcachev1.BlobPutResponse], error) {
	if !stream.Receive() {
		if err := stream.Err(); err != nil {
			return nil, err
		}
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("an empty upload: the first message must be the header"))
	}
	h, ok := stream.Msg().Part.(*buildcachev1.BlobPutRequest_Header)
	if !ok || h.Header == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("the first message of an upload must be the header"))
	}
	if m := h.Header.MaxBytes; m > 0 && (limit == 0 || m < limit) {
		limit = m
	}
	in, err := b.Put(h.Header, &putBody{s: stream}, limit)
	if err != nil {
		return nil, Code(err)
	}
	return connect.NewResponse(&buildcachev1.BlobPutResponse{Info: in}), nil
}

// Delete serves BlobDelete.
func Delete(b Backend, req *connect.Request[buildcachev1.BlobDeleteRequest]) (*connect.Response[buildcachev1.BlobDeleteResponse], error) {
	m := req.Msg
	res, err := b.Delete(m.GetKey(), m.MaxBytes, time.Duration(max(m.MaxAgeMs, 0))*time.Millisecond)
	if err != nil {
		return nil, Code(err)
	}
	return connect.NewResponse(res), nil
}
