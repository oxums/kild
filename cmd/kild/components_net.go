package main

// The networking components (OXU-634), built in so the server and
// `kild conformance net/bridge` / `kild conformance n/caddy` can run them in-process.
import (
	_ "github.com/lu2000luk/kild/plugins/ingress/caddy"
	_ "github.com/lu2000luk/kild/plugins/network/bridge"
)
