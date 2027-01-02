package tcphttp

import (
	"context"
	"fmt"
	"time"
)

// How the service behind an address is, in the info document (Info.State). A
// client shows it instead of guessing from a connection that failed; one that
// does not know a state shows its title and detail. New states may come.
const (
	StateRunning      = "running"
	StateStarting     = "starting"      // its process runs, nothing listens on the port yet
	StateNotListening = "not_listening" // the same for too long, or it stopped listening
	StateAsleep       = "asleep"        // the next connection wakes it; UDP wakes nothing, then it has words
	StateWaking       = "waking"
	StateDeploying    = "deploying" // nothing serves, and a deployment is on the way
	StateNoReplica    = "no_replica"
	StatePaused       = "paused"
	StateFailed       = "failed" // the deployment failed and nothing serves
	StateCrashed      = "crashed"
	StateStopped      = "stopped" // not deployed, or the port was removed
)

// words are what a state is called and what it means, for whoever uses the
// address: no log line and no error text of the service, which may be private.
func words(state, proto string, port int) (title, detail string) {
	switch state {
	case StateAsleep:
		if proto == ProtoUDP {
			return "The service is asleep", "UDP does not wake it: a web request or a TCP connection to it does, or somebody who starts it in Kild. Its owner can turn sleeping off in its Settings › Sleep."
		}
	case StateStarting:
		return "The service is starting", fmt.Sprintf("Its process runs, but nothing listens on its port %d yet. This is usual while an app loads, and it answers by itself once it is done. Its logs in Kild say how far it is.", port)
	case StateNotListening:
		return fmt.Sprintf("Nothing listens on port %d", port), fmt.Sprintf("The service runs, but its app does not listen on port %d. Its owner should check in Kild that the app listens there on 0.0.0.0 (all interfaces), not 127.0.0.1, that the port in Settings › Networking is the app's, and what its last log lines say.", port)
	case StateWaking:
		return "The service is waking up", "It slept because nobody used it, and starts now. It answers by itself once it is up."
	case StateDeploying:
		return "The service is being deployed", "A new version is on the way. It answers by itself once that runs."
	case StateNoReplica:
		return "No replica of the service runs", "It is deployed, but none of its replicas runs just now: they are being restarted, or their machine is away. It answers by itself once one runs. Its page in Kild says which it is."
	case StatePaused:
		return "The service is paused", "Somebody paused it in Kild. It answers again once it is resumed there."
	case StateFailed:
		return "The deployment failed", "Nothing serves this address. Its owner finds the reason and the fix on the deployment's page in Kild, and can deploy again there."
	case StateCrashed:
		return "The service crashed", "It ended by itself and is not started again. Its owner finds its last log lines on the deployment's page in Kild, and can deploy it again there."
	case StateStopped:
		return "The service is not running", "It is not deployed, or this port was removed from it. Its owner can check the service in Kild."
	}
	return "", ""
}

// state is how the service behind a is, "" when nobody can say.
func (s *Service) state(ctx context.Context, a *Address) string {
	if s.d.State == nil {
		return ""
	}
	state := s.d.State(ctx, s.meta(a), a.Protocol, a.PublicPort)
	if a.Protocol != ProtoUDP {
		return state
	}
	s.mu.Lock()
	t := s.targets[a.key()]
	s.mu.Unlock()
	silent := func() bool {
		at := t.refused.Load()
		return at != 0 && time.Since(time.Unix(0, at)) < refusedOld
	}
	switch {
	case t == nil:
	case state == StateAsleep && len(live(t.l4)) > 0:
		return StateRunning // paused in memory: a datagram reaches it, and it goes on
	case state == StateRunning && silent():
		return StateNotListening
	}
	return state
}
