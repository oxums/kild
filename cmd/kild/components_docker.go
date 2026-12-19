//go:build !usercli

package main

// c/docker (D49): the optional Docker / Podman container backend, compiled in
// so `kild conformance c/docker` and the server can run it in-process.
import _ "github.com/lu2000luk/kild/plugins/container/docker"
