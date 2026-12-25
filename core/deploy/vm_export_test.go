package deploy

import "sync"

// SleepLock is the lock that a start, stop or restart of a deployment holds.
func (e *Engine) SleepLock(depID string) *sync.Mutex { return e.sleep.lock(depID) }
