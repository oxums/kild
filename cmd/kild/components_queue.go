//go:build !usercli

package main

// Queue stores (D207, D251): q/builtin and q/redis. Each registers itself in
// init. q/fake is in conformance_builtin.go with the other fakes.
import (
	_ "github.com/lu2000luk/kild/plugins/queue/builtin"
	_ "github.com/lu2000luk/kild/plugins/queue/redis"
)
