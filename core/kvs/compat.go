package kvs

// What the Redis front (core/compat/resp) shares with the data API.

// KeyMissing tells a missing key from a missing store.
func KeyMissing(err error) bool { return err != nil && isKeyMissing(err) }

// Watcher takes one of the store's kv.watch.max slots.
func (s *Service) Watcher(k *KV) (release func(), ok bool) { return s.watcher(k) }
