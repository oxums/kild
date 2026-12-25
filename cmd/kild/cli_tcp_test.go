package main

import (
	"encoding/json"
	"errors"
	"slices"
	"testing"
)

func TestSetTCPClosed(t *testing.T) {
	var cfg map[string]any
	_ = json.Unmarshal([]byte(`{"domains":[{"host":"a.example.com","port":80},{"kind":"udp","port":53,"publicPort":23456},{"kind":"tcp","port":5432,"publicPort":23456,"proxyProtocol":true}]}`), &cfg)
	shut, changed := setTCPClosed(cfg, 23456, true)
	d := shut[2].(map[string]any)
	if !changed || len(shut) != 3 || d["closed"] != true || d["proxyProtocol"] != true || shut[1].(map[string]any)["closed"] != nil {
		t.Fatalf("closed %v: %v", changed, shut)
	}
	if cfg["domains"].([]any)[2].(map[string]any)["closed"] != nil {
		t.Error("the config read from the server changed")
	}
	cfg["domains"] = shut
	if _, changed = setTCPClosed(cfg, 23456, true); changed {
		t.Error("closing twice is a change")
	}
	if open, changed := setTCPClosed(cfg, 23456, false); !changed || open[2].(map[string]any)["closed"] != nil {
		t.Errorf("opened %v: %v", changed, open)
	}
}

// Closing is judged by the port that runs, not by a draft that nobody applied.
func TestPortDiffers(t *testing.T) {
	var p apiPorts
	_ = json.Unmarshal([]byte(`{"items":[{"kind":"udp","port":1,"state":"listening"},{"kind":"tcp","port":1,"state":"closed"},{"kind":"tcp","port":2,"state":"refusing"}]}`), &p)
	for _, c := range []struct {
		port   int
		closed bool
		want   bool
	}{{1, true, false}, {1, false, true}, {2, true, true}, {2, false, false}, {3, true, false}, {3, false, false}} {
		if got := p.differs(c.port, c.closed); got != c.want {
			t.Errorf("%+v: %v", c, got)
		}
	}
}

func TestPickTCPPort(t *testing.T) {
	var cfg map[string]any
	_ = json.Unmarshal([]byte(`{"domains":[{"host":"a.example.com","port":80},{"kind":"udp","port":53,"publicPort":5353},{"kind":"tcp","port":5432,"publicPort":23456},{"kind":"tcp","port":1}]}`), &cfg)
	if got := tcpPorts(cfg); !slices.Equal(got, []int{23456}) {
		t.Errorf("ports %v", got)
	}
	if tcpPorts(nil) != nil {
		t.Error("ports without a config")
	}
	if p, err := pickTCPPort("pg", []int{23456}); p != 23456 || err != nil {
		t.Errorf("%d %v", p, err)
	}
	for _, c := range []struct {
		ports []int
		cmd   string
	}{{nil, ""}, {[]int{1, 2}, "kild tcp pg --port 1"}} {
		_, err := pickTCPPort("pg", c.ports)
		var ce *cliError
		if !errors.As(err, &ce) || ce.Fix == "" || ce.Cmd != c.cmd {
			t.Errorf("%v: %+v", c.ports, err)
		}
	}
}
