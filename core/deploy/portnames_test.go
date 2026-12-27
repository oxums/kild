package deploy_test

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lu2000luk/kild/core/deploy"
	"github.com/lu2000luk/kild/core/domain"
)

// A port whose name leads to Cloudflare says that nobody can connect, though the
// app answers, and turns to open by itself once the record is changed.
func TestPortNameBehindCloudflare(t *testing.T) {
	newApps(t, "25565", "25566")
	w := newWorld(t)
	w.set("net.ports.name_check", 50)
	w.set("deploy.routes.resync_interval", 1000)
	var addr atomic.Value
	addr.Store("104.21.3.4")
	w.lookup = func(_ context.Context, h string) ([]string, error) {
		if h != "tcp.example.com" {
			t.Errorf("looked %s up", h)
		}
		return []string{addr.Load().(string)}, nil
	}
	w.publish(`"domains":[{"kind":"tcp","host":"tcp.example.com","port":25565,"publicPort":16869},{"kind":"tcp","host":"203.0.113.7","port":25566,"publicPort":16870}]`)
	w.boot(nil)
	w.waitState(w.deploy("v1").ID, domain.DeployActive, 15*time.Second)
	if p := w.portIs(16869, deploy.PortProxied); !strings.Contains(p.Message, "tcp.example.com:16869") || p.Host() != "tcp.example.com" {
		t.Errorf("%s: %s", p.Host(), p.Message)
	}
	w.portIs(16870, deploy.PortListening) // by address
	addr.Store("203.0.113.7")
	w.portIs(16869, deploy.PortListening)
}
