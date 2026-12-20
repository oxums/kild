package statuspage

import "strings"

// SelectionKind and SelectionID name the one store record that keeps the
// service choices an admin made in Settings › Status page › Choose services.
const (
	SelectionKind = "status.selection"
	SelectionID   = "page"
)

// Selection is what an admin changed from the defaults. An environment is
// shown when it is production unless Environments says otherwise; a service
// of a shown environment is shown when statuspage.page.new_services is on
// unless Services says otherwise. A service missing from Services is "new".
type Selection struct {
	Environments map[string]bool `json:"environments" doc:"Environment id: shown or hidden. Missing: shown when the environment is production."`
	Services     map[string]bool `json:"services" doc:"environmentId/resourceId: shown or hidden. Missing: a new service, shown when statuspage.page.new_services is on."`
	Components   map[string]bool `json:"components,omitempty" doc:"Platform component item key: shown or hidden. Missing: shown (while statuspage.page.show_components is on)."`
}

// ComponentShown says whether a platform component is listed.
func (s Selection) ComponentShown(key string) bool {
	v, ok := s.Components[key]
	return !ok || v
}

// ServiceKey is a service's key in Selection.Services.
func ServiceKey(envID, resID string) string { return envID + "/" + resID }

// IsProduction: Kild has no production flag, so an environment is production
// when it is protected (as the assistant's approvals already treat it) or its
// name is one of names (statuspage.page.production_names), case ignored.
func IsProduction(name string, protected bool, names string) bool {
	if protected {
		return true
	}
	for _, n := range strings.Split(names, ",") {
		if n = strings.TrimSpace(n); n != "" && strings.EqualFold(n, strings.TrimSpace(name)) {
			return true
		}
	}
	return false
}

// EnvShown says whether the page lists an environment's services.
func (s Selection) EnvShown(envID string, production bool) bool {
	if v, ok := s.Environments[envID]; ok {
		return v
	}
	return production
}

// ServiceShown says whether a service of a shown environment is listed.
func (s Selection) ServiceShown(envID, resID string, newShown bool) bool {
	if v, ok := s.Services[ServiceKey(envID, resID)]; ok {
		return v
	}
	return newShown
}

// Chosen says whether an admin picked the service (it is not new).
func (s Selection) Chosen(envID, resID string) bool {
	_, ok := s.Services[ServiceKey(envID, resID)]
	return ok
}

// Legacy maps the removed statuspage.page.environments setting (comma-separated
// environment ids) onto a selection over envIDs: exactly the listed ones are
// shown, so an upgrade leaves the page as it was. An empty list was never
// configured (it meant "no services"): it gets the new production default.
func Legacy(list string, envIDs []string) (Selection, bool) {
	listed := map[string]bool{}
	for _, id := range strings.Split(list, ",") {
		if id = strings.TrimSpace(id); id != "" {
			listed[id] = true
		}
	}
	if len(listed) == 0 {
		return Selection{}, false
	}
	s := Selection{Environments: make(map[string]bool, len(envIDs))}
	for _, id := range envIDs {
		s.Environments[id] = listed[id]
	}
	return s, true
}
