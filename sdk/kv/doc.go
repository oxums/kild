// Package kv is the Go client for a Kild key-value store (the kv data API, D207). It only needs net/http.
//
// Kild sets <NAME>_KV_URL and <NAME>_KV_TOKEN on a service when the canvas connects it to a store.
//
//	db, err := kv.FromEnv("sessions") // reads SESSIONS_KV_URL and SESSIONS_KV_TOKEN
//	if err != nil { log.Fatal(err) }
//
//	_, err = db.Put(ctx, "user/42", map[string]any{"name": "Ada"}, kv.PutOptions{TTL: time.Hour})
//	e, err := db.Get(ctx, "user/42") // errors.Is(err, kv.ErrNotFound) when missing or expired
//
//	// Compare-and-set: write only if nobody changed the key since it was read.
//	_, err = db.Put(ctx, "user/42", updated, kv.PutOptions{IfVersion: e.Version})
//	var ke *kv.Error
//	if errors.As(err, &ke) && ke.Code == "version_mismatch" { /* read again; ke.CurrentVersion */ }
//
//	for k, err := range db.Keys(ctx, kv.ListOptions{Prefix: "user/"}) { ... }
//	for ev, err := range db.Watch(ctx, kv.WatchOptions{Prefix: "config/"}) { ... }
//
// Reads and plain writes are retried after a 429 (honouring Retry-After), a 503 or a network error. Incr,
// Bulk and conditional writes are retried only after a 429 or when the request was never sent, since the
// server may have applied one whose answer was lost.
package kv
