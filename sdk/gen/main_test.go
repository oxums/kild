package main

import (
	"os"
	"strings"
	"testing"
)

// The repository's Python contracts must be the ones SOURCE describes: an edit by hand shows here, without a network.
func TestPythonContractsMatchTheirStamp(t *testing.T) {
	code, err := hashDir("../../" + pythonDir)
	if err != nil {
		t.Fatal(err)
	}
	if b := read(t, "../../"+pythonDir+"/"+stampFile); !strings.Contains(b, "\ncode "+code+"\n") {
		t.Fatal("sdk/python/src/kild_component/gen was changed by hand: run `just gen`")
	}
}

func read(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
