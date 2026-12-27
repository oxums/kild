package component

import "encoding/json"

// SecretConfig returns an instance's component id and full config, secrets
// included. Only for the core handing one component's settings to another
// over a component socket (a DNS provider's to the router for DNS-01,
// core/dns), and for moving a backend's registryAuth to the registry logins
// (core/reglogin); never for an API answer or a log line.
func (h *Host) SecretConfig(id string) (string, json.RawMessage, error) {
	in, err := h.instance(id)
	if err != nil {
		return "", nil, err
	}
	rec := in.record()
	return rec.Component, rec.Config, nil
}
