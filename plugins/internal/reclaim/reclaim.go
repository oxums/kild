// Package reclaim frees what a killed in-process component instance held.
// A component process that dies frees its ports, child processes and tailnet
// nodes with it; an in-process instance the host kills (a crash, a
// conformance restart) is only cut off, its Close never runs, so the instance
// the host builds next would find the ports taken. Take closes the previous
// holder of the same key (component id + instance id) before the new one
// starts.
package reclaim

import "sync"

type holder struct{ close func() }

var (
	mu   sync.Mutex
	live = map[string]*holder{}
)

// Take registers closeFn under key, first closing what an earlier instance
// registered there. The returned release forgets the registration (call it
// from Close); it is a no-op once a newer instance has taken the key.
func Take(key string, closeFn func()) (release func()) {
	h := &holder{close: closeFn}
	mu.Lock()
	prev := live[key]
	live[key] = h
	mu.Unlock()
	if prev != nil {
		prev.close()
	}
	return func() {
		mu.Lock()
		defer mu.Unlock()
		if live[key] == h {
			delete(live, key)
		}
	}
}
