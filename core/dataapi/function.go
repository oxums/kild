package dataapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Function tokens (D358). A function's token says only which function it is
// and when it ends:
//
//	kdt_ base64url("v2|<key id>|<function id>|<end, Unix seconds>") "." base64url(mac)
//
// It carries no rights. What it opens is asked for at every request
// (Options.Grant: the function's connections on the canvas), so a connection
// that is removed is refused at the next request, and one that is added works
// without a new token. A request that stays open (a watch, a long statement)
// is asked about again every Options.Recheck and cut when the answer changed.
//
// It is good only in a request the function runner passed on for the function
// it was made for (FromFunction): one that leaks opens nothing from anywhere
// else, another function on the same runner included.

// Errors of Options.Grant.
var (
	ErrNoEdge   = errors.New("no connection on the canvas")
	ErrNoTokens = errors.New("no token for this function")
)

// MintFunction makes function's token, good until then.
func MintFunction(k Key, function string, until time.Time) string {
	return seal(k, strings.Join([]string{"v2", k.ID, function, strconv.FormatInt(until.Unix(), 10)}, "|"))
}

// FromFunction marks a request as one that function id sent, which its runner
// has vouched for.
func FromFunction(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, senderKey{}, id)
}

type (
	senderKey struct{}
	callerKey struct{}
)

// Caller is the function whose own token a request carries.
func Caller(ctx context.Context) (fn Resource, ok bool) {
	fn, ok = ctx.Value(callerKey{}).(Resource)
	return fn, ok
}

// Refusal is why a request may not go on.
type Refusal struct {
	Status              int
	Code, Title, Detail string
}

func (e *Refusal) Error() string { return e.Title + ": " + e.Detail }

func (e *Refusal) write(w http.ResponseWriter) { Problem(w, e.Status, e.Code, e.Title, e.Detail) }

// Refused is why a request was cut while it ran: its function lost the
// connection, or its token ended. nil: it was not, or the client left.
func Refused(ctx context.Context) *Refusal {
	var why *Refusal
	errors.As(context.Cause(ctx), &why)
	return why
}

// serveFunction goes on with a request whose function token has a good signature.
func (s *Server) serveFunction(w http.ResponseWriter, r *http.Request, t Token, fn Resource, kind, verb string, h Handler) {
	switch sender, _ := r.Context().Value(senderKey{}).(string); sender {
	case fn.ID:
	case "":
		Problem(w, http.StatusForbidden, "token_inside_only", "This token works only inside its function",
			fmt.Sprintf("It is %s's own token (KILD_TOKEN), which Kild takes only from the function while it runs. From anywhere else, use a service's resource token (KV_TOKEN, QUEUE_TOKEN), or an API token for the rest of the API. If you did not put it here yourself, it leaked: it ends by itself at %s.",
				fn.Name, t.Expires.UTC().Format(time.TimeOnly)+" UTC"))
		return
	default: // it may be of another project: no name
		Problem(w, http.StatusForbidden, "token_other_function", "This token belongs to another function",
			"A function's token works only in the function it was made for. Send this function's own: KILD_TOKEN, or kild.token in wasi:config. To let this function use the resource, draw a line from it to the resource on the canvas.")
		return
	}
	if s.o.Grant == nil {
		Problem(w, http.StatusForbidden, "no_function_tokens", "Functions have no tokens here", "This server gives functions no tokens of their own. Use the token variables of the resources the function is connected to.")
		return
	}
	res, no := s.granted(r.Context(), t, r.PathValue("id"), kind, verb)
	if no != nil {
		no.write(w)
		return
	}
	if !s.admit(w, r, "fn/"+fn.ID+"/"+res.ID, kind, res) {
		return
	}
	ctx, cancel := context.WithCancelCause(context.WithValue(r.Context(), callerKey{}, fn))
	defer cancel(nil)
	go s.watch(ctx, cancel, t, res.ID, kind, verb)
	out := &started{ResponseWriter: w}
	h(out, r.WithContext(ctx), res)
	if no := Refused(ctx); no != nil && !out.yes { // handlers say nothing when the context has ended, as when the client left
		no.write(w)
	}
}

// started knows whether an answer has begun.
type started struct {
	http.ResponseWriter
	yes bool
}

func (s *started) WriteHeader(status int) { s.yes = true; s.ResponseWriter.WriteHeader(status) }

func (s *started) Write(b []byte) (int, error) { s.yes = true; return s.ResponseWriter.Write(b) }

func (s *started) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// watch asks again while a request is open, and cuts it when the answer changed.
func (s *Server) watch(ctx context.Context, cancel context.CancelCauseFunc, t Token, id, kind, verb string) {
	every := time.Second
	if s.o.Recheck != nil {
		every = s.o.Recheck()
	}
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if _, no := s.granted(ctx, t, id, kind, verb); no != nil && ctx.Err() == nil {
				cancel(no)
				return
			}
		}
	}
}

// granted is what t's function may use under ref now.
func (s *Server) granted(ctx context.Context, t Token, ref, kind, verb string) (Resource, *Refusal) {
	unavailable := &Refusal{http.StatusServiceUnavailable, "unavailable", "Could not check the token", "Kild could not read the function's connections just now. Retry in a moment."}
	if !s.now().Before(t.Expires) {
		return Resource{}, &Refusal{http.StatusUnauthorized, "token_expired", "This token has ended",
			"Kild gives a function a new token before the old one ends (functions.token.ttl), and the variable KILD_TOKEN stays as it was when this instance started. Read kild.token from wasi:config right before the request, or start with a new instance."}
	}
	fn, err := s.o.Lookup(ctx, t.Resource)
	if errors.Is(err, ErrUnknown) {
		return Resource{}, &Refusal{http.StatusUnauthorized, "token_unknown_resource", "Token of a function that is gone", "The function this token was made for no longer exists. Deploy it again."}
	}
	var (
		res   Resource
		verbs []string
	)
	if err == nil {
		res, verbs, err = s.o.Grant(ctx, fn, ref)
	}
	switch {
	case errors.Is(err, ErrNoEdge):
		// The same words whether ref exists somewhere else or not.
		return Resource{}, &Refusal{http.StatusForbidden, "not_connected", fn.Name + " is not connected to " + ref,
			fmt.Sprintf("Nothing connects %s to %q in its environment, so its token does not open it. Draw a line from %s to it on the canvas and apply the change: it works at the next request, without a deployment. Kild takes the resource's name or its id here.", fn.Name, ref, fn.Name)}
	case errors.Is(err, ErrNoTokens):
		return Resource{}, &Refusal{http.StatusForbidden, "no_function_tokens", "This function has no token",
			"Previews of pull requests from forks run code that nobody in the project wrote, so their functions get no token (D15). Open the pull request from a branch of the repository itself to try it with one."}
	case err != nil:
		s.o.Log.Warn("data API: a function's connections", "function", t.Resource, "err", err)
		return Resource{}, unavailable
	}
	if want := Kinds[kind]; want != "" && res.Kind != want {
		return Resource{}, wrongKind(res, want)
	}
	if !slices.Contains(verbs, verb) {
		return Resource{}, &Refusal{http.StatusForbidden, "token_verb", fmt.Sprintf("%s may not %s here", fn.Name, verb),
			fmt.Sprintf("Its connection to %s lets it %s, not %s. Give the function the variable with more rights (KV_TOKEN in place of KV_READ_TOKEN, QUEUE_TOKEN in place of QUEUE_PUBLISH_TOKEN) and apply the change: it works at the next request, without a deployment.", res.Name, strings.Join(verbs, " and "), verb)}
	}
	return res, nil
}

var tokens = regexp.MustCompile(tokenPrefix + `[A-Za-z0-9_-]+(\.[A-Za-z0-9_-]*)?`)

// Mask takes the tokens out of text that is kept or shown.
func Mask(text string) string {
	if !strings.Contains(text, tokenPrefix) {
		return text
	}
	return tokens.ReplaceAllString(text, tokenPrefix+"***")
}
