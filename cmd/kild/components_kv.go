//go:build !usercli

package main

// Key-value stores (D207, D271): kv/builtin and kv/redis. Each registers
// itself in init. kv/fake is in conformance_builtin.go with the other fakes.
import (
	_ "github.com/lu2000luk/kild/plugins/kv/builtin"
	_ "github.com/lu2000luk/kild/plugins/kv/redis"
)
