package main

import (
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
)

func TestCompileEvents(t *testing.T) {
	var shown, printed []string
	log := func(s string) { printed = append(printed, s) }
	show := func(s string) { shown = append(shown, s) }
	out, err := compileEvents(strings.NewReader("{\"type\":\"state\",\"state\":\"building\",\"text\":\"Compiling\"}\n\n{\"type\":\"log\",\"text\":\"x\"}\n"+
		"{\"type\":\"result\",\"result\":{\"outcome\":\"errors\",\"diagnostics\":[{\"file\":\"main.go\",\"line\":3,\"column\":5,\"severity\":\"error\",\"message\":\"undefined: x\",\"hint\":\"declare it\"}],\"component\":{}}}\n"), show, log)
	if err != nil || out.Outcome != "errors" || len(shown) != 1 || shown[0] != "Compiling" || len(printed) != 1 || printed[0] != "x" {
		t.Fatalf("%+v %v, shown %q, printed %q", out, err, shown, printed)
	}
	if got := out.Diagnostics[0].String(); got != "main.go:3:5: error: undefined: x. Declare it" {
		t.Errorf("printed %q", got)
	}
	if b, err := json.Marshal(out); err != nil || !strings.Contains(string(b), `"component":{}`) {
		t.Errorf("--json leaves out what the CLI does not read: %s %v", b, err)
	}
	if err := compileReport("f", out); err != exitCode(1) {
		t.Errorf("code that does not compile ended with %v, want exit status 1", err)
	}
	if _, err := compileEvents(strings.NewReader("{\"type\":\"state\"}\n"), show, log); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("a stream without a result: %v", err)
	}
}
