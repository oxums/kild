package kit

import (
	"crypto/sha256"
	"errors"
	"net/http"
	"sync"
	"time"
)

// fastRetry is how long a model that has no fast tier is asked at standard
// speed only, before Kild tries again (access may have been granted since).
const fastRetry = time.Hour

// Fast remembers which models a provider would not answer on its fast tier.
type Fast struct{ refused sync.Map } // sha256 of base, key and model → time.Time

// TryFast asks on the fast tier when want is set, and at standard speed when
// the provider refuses that: no fast tier for the model, no access for the
// key, or the tier's own rate limit. ask must fail before any output, and
// should not wait and retry when fast is true.
func TryFast[T any](f *Fast, want bool, base, key, model string, ask func(fast bool) (T, error)) (T, error) {
	id := sha256.Sum256([]byte(base + "\x00" + key + "\x00" + model))
	if until, ok := f.refused.Load(id); ok && time.Now().Before(until.(time.Time)) {
		want = false
	}
	if !want {
		return ask(false)
	}
	v, err := ask(true)
	var ke *Error
	if err == nil || !errors.As(err, &ke) || ke.Status == 0 || ke.Status == http.StatusUnauthorized {
		return v, err
	}
	v, err = ask(false)
	switch ke.Status {
	case http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound, http.StatusUnprocessableEntity:
		if err == nil { // the same request passed without it: the tier was the problem
			f.refused.Store(id, time.Now().Add(fastRetry))
		}
	}
	return v, err
}

// IsFast reports whether a provider's service_tier names its fast tier.
func IsFast(tier string) bool { return tier == "priority" || tier == "fast" || tier == "ultrafast" }
