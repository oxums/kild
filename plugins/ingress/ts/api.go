package ts

import (
	"context"
	"errors"
	"net/http"
	"net/url"

	"github.com/lu2000luk/kild/core/tailscale"
)

// api is the slice of the Tailscale API n/ts uses to define Tailscale
// Services (D126). Shapes are from the published OpenAPI spec
// (https://api.tailscale.com/api/v2?outputOpenapiSchema=true, tag "Services"
// and "PolicyFile"; tailscale.com/kb/1552/tailscale-services):
//
//	GET    /tailnet/{t}/services                            services:read  → {"vipServices":[VIPServiceInfo]}
//	PUT    /tailnet/{t}/services/{svc}                      services       create or update a VIPServiceInfo
//	DELETE /tailnet/{t}/services/{svc}                      services
//	GET    /tailnet/{t}/services/{svc}/device/{id}/approved services, devices:core → {"approved","autoApproved"}
//	GET    /tailnet/{t}/acl  (Accept: application/json)     policy_file:read
type api struct{ *tailscale.API }

// service is VIPServiceInfo, the fields Kild reads and writes.
type service struct {
	Name    string   `json:"name"`
	Addrs   []string `json:"addrs,omitempty"`
	Comment string   `json:"comment,omitempty"`
	Ports   []string `json:"ports,omitempty"`
	Tags    []string `json:"tags,omitempty"`
}

// scopeHelp says which credentials to make, for every credentials error.
const scopeHelp = "In the Tailscale admin console › Settings › Trust credentials (https://login.tailscale.com/admin/settings/trust-credentials), " +
	"create an OAuth client with the scope services (write), and optionally policy_file:read (Kild checks autoApprovers) and devices:core (Kild checks this host's approval; pick the service tag when it asks for tags), " +
	"then paste its client ID and secret into the n/ts settings"

func (a *api) services(ctx context.Context) (map[string]service, error) {
	var res struct {
		VIPServices []service `json:"vipServices"`
	}
	if err := a.Do(ctx, http.MethodGet, "/services", nil, &res); err != nil {
		return nil, err
	}
	out := make(map[string]service, len(res.VIPServices))
	for _, s := range res.VIPServices {
		out[s.Name] = s
	}
	return out, nil
}

func (a *api) put(ctx context.Context, s service) error {
	return a.Do(ctx, http.MethodPut, "/services/"+url.PathEscape(s.Name), s, nil)
}

func (a *api) delete(ctx context.Context, name string) error {
	err := a.Do(ctx, http.MethodDelete, "/services/"+url.PathEscape(name), nil, nil)
	if errors.Is(err, tailscale.ErrNotFound) {
		return nil
	}
	return err
}

// approved reports whether device may serve the Service.
func (a *api) approved(ctx context.Context, name, device string) (bool, error) {
	var res struct {
		Approved bool `json:"approved"`
	}
	err := a.Do(ctx, http.MethodGet, "/services/"+url.PathEscape(name)+"/device/"+url.PathEscape(device)+"/approved", nil, &res)
	return res.Approved, err
}

// autoApprovers reads the policy file's autoApprovers.services: a Service
// name (svc:x) or service tag → the tags, users and groups that approve hosts
// for it (tailscale.com/kb/1552/tailscale-services, "autoApprovers").
func (a *api) autoApprovers(ctx context.Context) (map[string][]string, error) {
	var res struct {
		AutoApprovers struct {
			Services map[string][]string `json:"services"`
		} `json:"autoApprovers"`
	}
	if err := a.Do(ctx, http.MethodGet, "/acl", nil, &res); err != nil {
		return nil, err
	}
	return res.AutoApprovers.Services, nil
}
