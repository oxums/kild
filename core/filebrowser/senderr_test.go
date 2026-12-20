package filebrowser

import (
	"errors"
	"fmt"
	"io"
	"testing"

	"connectrpc.com/connect"

	"github.com/lu2000luk/kild/core/terminal"
)

// A Send that hits io.EOF must surface the component's own answer (409, not 502).
func TestSendErrKeepsComponentAnswer(t *testing.T) {
	exists := connect.NewError(connect.CodeAlreadyExists, errors.New("a.txt exists"))
	got := Err(sendErr(fmt.Errorf("write envelope: %w", io.EOF), exists))
	var p *terminal.Problem
	if !errors.As(got, &p) || p.Status != 409 {
		t.Fatalf("got %v, want the 409 problem", got)
	}
	other := errors.New("broken pipe")
	if got := sendErr(other, exists); !errors.Is(got, other) {
		t.Fatalf("a non-EOF send error was dropped: %v", got)
	}
}
