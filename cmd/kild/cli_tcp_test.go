package main

import (
	"encoding/json"
	"errors"
	"slices"
	"testing"
)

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
