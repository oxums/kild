package main

import (
	"os"
	"strings"
	"testing"
)

func TestTrimKeepsServicesOnly(t *testing.T) {
	in := `from connectrpc.client import ConnectClient
from connectrpc.code import Code
from connectrpc.server import ConnectASGIApplication


class XService(Protocol):
    async def a(self): ...

class XServiceASGIApplication(ConnectASGIApplication[XService]):
    pass


class XServiceClient(ConnectClient):
    async def a(self): ...

class XServiceSync(Protocol):
    def a(self): ...

class XServiceClientSync(ConnectClientSync):
    pass
`
	got := string(trim([]byte(in)))
	want := `from connectrpc.code import Code


class XService(Protocol):
    async def a(self): ...

class XServiceSync(Protocol):
    def a(self): ...
`
	if got != want {
		t.Fatalf("got:\n%s", got)
	}
}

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
