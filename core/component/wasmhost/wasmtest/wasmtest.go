// Package wasmtest is a stand-in for `f-wasm component` that does what a test
// asks, also what the real one never would: the test's own binary, started
// again (Main in TestMain, Env in the options).
package wasmtest

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/lu2000luk/kild/core/component/wasmhost"
	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
	egressv1 "github.com/lu2000luk/kild/gen/kild/egress/v1"
)

const env = "KILD_TEST_F_WASM"

// ID is the component it runs, whatever the file says.
const ID = "e/wasm-hello"

// Env makes the test binary the stand-in. start is what it does before it is ready: "", "refuse", "mute", "exit" or
// "early" (it is ready twice).
func Env(start string) []string { return append(os.Environ(), env+"="+start+".") }

// Main runs the stand-in when this process was started as one. Call it first in TestMain.
func Main() {
	how, ok := os.LookupEnv(env)
	if !ok {
		return
	}
	run(strings.TrimSuffix(how, "."))
	os.Exit(0)
}

func answer(id uint64, code uint32, body []byte) {
	b := binary.BigEndian.AppendUint32(nil, uint32(12+len(body)))
	b = binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint64(b, id), code)
	_, _ = os.Stdout.Write(append(b, body...))
}

func frame(r io.Reader) []byte {
	var head [4]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		os.Exit(0) // Kild stops it
	}
	b := make([]byte, binary.BigEndian.Uint32(head[:]))
	if _, err := io.ReadFull(r, b); err != nil {
		os.Exit(0)
	}
	return b
}

func hang() { time.Sleep(time.Hour) } // select {} would be a deadlock, which Go ends

func run(start string) {
	in := bufio.NewReader(os.Stdin)
	first := frame(in)
	var s wasmhost.Settings
	if err := json.Unmarshal(first, &s); err != nil || !slices.Equal(os.Args[1:], []string{"component"}) {
		answer(0, 9, fmt.Appendf(nil, "bad start: %v %q", err, os.Args))
		os.Exit(1)
	}
	line, _ := json.Marshal(map[string]any{"level": "info", "msg": "settings", "settings": string(first)})
	fmt.Fprintln(os.Stderr, string(line))
	switch start {
	case "refuse":
		answer(0, 9, []byte("the component imports wasi:http/types, and its package does not declare that"))
		os.Exit(1)
	case "mute":
		hang()
	case "exit":
		fmt.Fprintln(os.Stderr, "memory allocation of 64 bytes failed")
		os.Exit(7)
	case "early":
		answer(0, 0, nil)
	}
	answer(0, 0, nil)
	limit := time.Duration(s.CallTimeoutMs) * time.Millisecond
	for {
		b := frame(in)
		id, n := binary.BigEndian.Uint64(b), int(binary.BigEndian.Uint16(b[8:]))
		method, body := string(b[10:10+n]), b[10+n:]
		// end is what the real one does when a call goes over a limit.
		end := func(code uint32, why string) {
			answer(id, code, []byte(why))
			answer(0, code, []byte(why))
			os.Exit(1)
		}
		switch _, name, _ := strings.Cut(method[1:], "/"); name {
		case "GetInfo":
			out, _ := proto.Marshal(&componentv1.GetInfoResponse{Id: ID, Kind: "egress", Version: "1.0.0", DisplayName: "Wasm hello",
				Contracts:      []*componentv1.ContractVersion{{Name: "component", Versions: []string{"1.0"}}, {Name: "egress", Versions: []string{"1.0"}}},
				InstanceSchema: []byte(`{"type":"object"}`), ConfigVersion: 1})
			answer(id, 0, out)
		case "Configure", "Reconcile", "ValidateConfig":
			answer(id, 0, nil)
		case "Check": // grpc.health.v1
			out, _ := proto.Marshal(wrapperspb.Int32(1))
			answer(id, 0, out)
		case "Ensure": // the project says what goes wrong
			req := &egressv1.EnsureRequest{}
			_ = proto.Unmarshal(body, req)
			switch req.ProjectId {
			case "loop":
				time.Sleep(limit)
				end(4, "the component's call "+method+" did not finish in time and was stopped: raise component.wasm.call_timeout")
			case "memory":
				end(8, "the component ran out of memory: raise component.wasm.memory")
			case "silent":
				hang()
			case "slow":
				time.Sleep(200 * time.Millisecond)
			case "die":
				fmt.Fprintln(os.Stderr, "Segmentation fault")
				os.Exit(3)
			case "huge":
				_, _ = os.Stdout.Write([]byte{0xff, 0xff, 0xff, 0xff})
				hang()
			case "short":
				_, _ = os.Stdout.Write([]byte{0, 0, 0, 1, 1})
				hang()
			case "stranger":
				answer(id+1, 0, nil)
				hang()
			case "noise":
				_, _ = os.Stdout.WriteString("hello, I am no frame at all\n")
				hang()
			case "closed":
				_ = os.Stdout.Close()
				hang()
			}
			out, _ := proto.Marshal(&egressv1.EnsureResponse{PublicAddress: req.ProjectId})
			answer(id, 0, out)
		default:
			answer(id, 12, []byte("this component does not implement "+method))
		}
	}
}
