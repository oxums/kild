package vars

import (
	"context"
	"crypto/rand"
	"fmt"
	"math/big"
	"strconv"
	"strings"

	"github.com/lu2000luk/kild/core/domain"
	"github.com/lu2000luk/kild/core/secrets"
)

// ---- sealed values ----

// SharedOwner is the owner id sealed shared variables are bound to.
const SharedOwner = "shared"

// sealAD binds a ciphertext to its environment, owner (resource id or
// "shared") and name, so values cannot be swapped between rows or copied to
// another environment (docs/11 "Secrets at rest").
func sealAD(envID, owner, name string) string {
	return "kild.var/" + envID + "/" + owner + "/" + name
}

// Seal encrypts a variable value under the project's data key. The result is
// what the document stores (Variable.Value, with Sealed set).
func Seal(ctx context.Context, s secrets.Sealer, ks secrets.KeyStore, projectID, envID, owner, name, plaintext string) (string, error) {
	return s.Seal(ctx, ks, secrets.Project(projectID), sealAD(envID, owner, name), []byte(plaintext))
}

// Opener decrypts one stored sealed value.
type Opener func(ctx context.Context, owner, name, sealed string) (string, error)

// NewOpener opens values of environment envID.
func NewOpener(s secrets.Sealer, ks secrets.KeyStore, envID string) Opener {
	return func(ctx context.Context, owner, name, sealed string) (string, error) {
		if !secrets.IsSealed(sealed) {
			return sealed, nil // stored before sealing existed (P0 documents): plaintext
		}
		b, err := s.Open(ctx, ks, sealAD(envID, owner, name), sealed)
		if err != nil {
			return "", fmt.Errorf("sealed variable %s cannot be decrypted here (%w). It was probably copied from another environment, "+
				"or the master key changed: set its value again in this environment's variables", name, err)
		}
		return string(b), nil
	}
}

// OpenDocument returns a copy of doc whose sealed values are decrypted, for
// in-memory use only (log redaction). Values that fail to open are left out.
func OpenDocument(ctx context.Context, open Opener, doc *domain.Document) *domain.Document {
	if doc == nil {
		return nil
	}
	d := doc.Clone()
	fix := func(owner string, m map[string]domain.Variable) {
		for k, v := range m {
			if IsSealed(v) {
				pt, err := open(ctx, owner, k, v.Value)
				if err != nil {
					pt = ""
				}
				v.Value = pt
				m[k] = v
			}
		}
	}
	for id, r := range d.Resources {
		if r != nil {
			fix(id, r.Variables)
		}
	}
	fix(SharedOwner, d.SharedVariables)
	return d
}

// ---- names ----

// ValidateName checks a user variable name: an environment variable name, not
// in the KILD_ prefix Kild reserves.
func ValidateName(name string) error {
	if name == "" || len(name) > 255 {
		return fmt.Errorf("%w: variable name %q must be 1 to 255 characters", domain.ErrInvalid, name)
	}
	for i, c := range name {
		if ok := c == '_' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || i > 0 && c >= '0' && c <= '9'; !ok {
			return fmt.Errorf("%w: variable name %q may only use letters, digits and _ and must not start with a digit", domain.ErrInvalid, name)
		}
	}
	if name == "KILD" || strings.HasPrefix(name, "KILD_") {
		return fmt.Errorf("%w: %s: names starting with KILD_ are reserved for the variables Kild provides; pick another name", domain.ErrInvalid, name)
	}
	return nil
}

// ---- template functions ----

const defaultAlphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"

// ExpandFunctions replaces ${{ secret(length, alphabet) }} and
// ${{ randomInt(min, max) }} with generated values. Staging calls it, so the
// result is stored once and every deployment sees the same value.
func ExpandFunctions(value string) (string, error) {
	refs := Parse(value)
	if len(refs) == 0 {
		return value, nil
	}
	var b strings.Builder
	last := 0
	for _, r := range refs {
		if r.Func == "" {
			continue
		}
		out, err := callFunction(r)
		if err != nil {
			return "", err
		}
		b.WriteString(value[last:r.Start])
		b.WriteString(out)
		last = r.End
	}
	b.WriteString(value[last:])
	return b.String(), nil
}

func callFunction(r Ref) (string, error) {
	arg := func(i int, def string) string {
		if i < len(r.Args) && r.Args[i] != "" {
			return strings.Trim(r.Args[i], `"'`)
		}
		return def
	}
	switch r.Func {
	case "secret":
		n, err := strconv.Atoi(arg(0, "32"))
		if err != nil || n < 1 || n > 4096 {
			return "", fmt.Errorf("%w: ${{ %s }}: length must be a number from 1 to 4096", domain.ErrInvalid, r.Raw)
		}
		alpha := []rune(arg(1, defaultAlphabet))
		if len(alpha) < 2 {
			return "", fmt.Errorf("%w: ${{ %s }}: the alphabet needs at least 2 characters", domain.ErrInvalid, r.Raw)
		}
		out := make([]rune, n)
		for i := range out {
			out[i] = alpha[randInt(int64(len(alpha)))]
		}
		return string(out), nil
	case "randomInt":
		lo, err1 := strconv.ParseInt(arg(0, ""), 10, 64)
		hi, err2 := strconv.ParseInt(arg(1, ""), 10, 64)
		if err1 != nil || err2 != nil || hi < lo {
			return "", fmt.Errorf("%w: ${{ %s }}: write randomInt(min, max) with whole numbers, min ≤ max", domain.ErrInvalid, r.Raw)
		}
		return strconv.FormatInt(lo+randInt(hi-lo+1), 10), nil
	}
	return "", fmt.Errorf("%w: ${{ %s }}: unknown function %s; the functions are secret(length, alphabet) and randomInt(min, max)", domain.ErrInvalid, r.Raw, r.Func)
}

func randInt(n int64) int64 {
	v, err := rand.Int(rand.Reader, big.NewInt(n))
	if err != nil {
		panic(err) // crypto/rand never fails on supported platforms
	}
	return v.Int64()
}

// ---- resolution ----

// Resolved is a resource's final environment, frozen on a deployment.
type Resolved struct {
	Build map[string]string `json:"build"` // build-time values (scope build or both)
	Run   map[string]string `json:"run"`   // run-time values (scope run or both)
	// Secret names the keys whose value is, or was built from, a sealed value:
	// they are stored sealed on the deployment and redacted in logs.
	Secret   map[string]bool `json:"secret,omitempty"`
	Warnings []string        `json:"warnings,omitempty"`
}

// Input is what Resolve needs besides the document.
type Input struct {
	Doc        *domain.Document
	ResourceID string
	// Platform returns a resource's platform values (KILD_* names); the
	// deploy engine fills deployment-time values for ResourceID itself.
	Platform func(resID string) map[string]string
	Open     Opener
	// Broken says why a resource's connection string has no values although it
	// is on ("" when that is right); Resolve then fails. nil: an empty value is only a warning.
	Broken func(resID string) string
	// RailwayAliases adds the RAILWAY_* names next to KILD_* (vars.railway_aliases).
	RailwayAliases bool
}

// Resolve computes a resource's environment: its own variables, the shared
// variables attached to it, its image exports and the platform values, with
// every ${{ … }} reference expanded. Lookup order for ${{ KEY }}: the
// service's own variable, its export, then the platform value; a user PORT
// or RAILWAY_* variable wins over the one Kild would set. A reference that
// matches nothing becomes "" with a warning (as on Railway); a cycle is an error.
func Resolve(ctx context.Context, in Input) (*Resolved, error) {
	d := in.Doc
	r := d.Resources[in.ResourceID]
	if r == nil {
		return nil, fmt.Errorf("resource %s: %w", in.ResourceID, domain.ErrNotFound)
	}
	ev := &evaluator{ctx: ctx, in: in, res: NewResolver(d), memo: map[string]value{}, onStack: map[string]bool{}, platform: map[string]map[string]string{}}
	out := &Resolved{Build: map[string]string{}, Run: map[string]string{}, Secret: map[string]bool{}}
	put := func(name string, v value, scope domain.VariableScope) {
		if scope != domain.VarRun {
			out.Build[name] = v.s
		}
		if scope != domain.VarBuild {
			out.Run[name] = v.s
		}
		if v.secret {
			out.Secret[name] = true
		}
	}
	// Platform values first, so user variables of the same name replace them.
	for _, p := range PlatformDefs {
		val := ev.platformOf(in.ResourceID)[p.Name]
		if val == "" {
			continue
		}
		scope := domain.VariableScope("")
		if p.RunOnly {
			scope = domain.VarRun
		}
		put(p.Name, value{s: val, secret: p.Secret}, scope)
		if in.RailwayAliases && p.Alias != "" {
			put(p.Alias, value{s: val, secret: p.Secret}, scope)
		}
	}
	for _, k := range sortedKeys(Exports(r)) {
		v, err := ev.eval(in.ResourceID + "/" + k)
		if err != nil {
			return nil, err
		}
		put(k, v, "")
	}
	for _, k := range r.SharedVariables {
		sv, ok := d.SharedVariables[k]
		if !ok {
			out.Warnings = append(out.Warnings, fmt.Sprintf("shared variable %s is attached but no longer exists; it is left out", k))
			continue
		}
		v, err := ev.eval("shared/" + k)
		if err != nil {
			return nil, err
		}
		put(k, v, sv.Scope)
	}
	for _, k := range sortedKeys(r.Variables) {
		v, err := ev.eval(in.ResourceID + "/" + k)
		if err != nil {
			return nil, err
		}
		put(k, v, r.Variables[k].Scope)
	}
	out.Warnings = append(out.Warnings, ev.warnings...)
	if len(out.Secret) == 0 {
		out.Secret = nil
	}
	return out, nil
}

type value struct {
	s      string
	secret bool
}

type evaluator struct {
	ctx      context.Context
	in       Input
	res      *Resolver
	memo     map[string]value
	onStack  map[string]bool
	stack    []string
	platform map[string]map[string]string
	warnings []string
}

func (e *evaluator) platformOf(id string) map[string]string {
	m, ok := e.platform[id]
	if !ok {
		if e.in.Platform != nil {
			m = e.in.Platform(id)
		}
		e.platform[id] = m
	}
	return m
}

// eval returns a node's expanded value ("<resourceId>/<KEY>" or "shared/<KEY>").
func (e *evaluator) eval(node string) (value, error) {
	if v, ok := e.memo[node]; ok {
		return v, nil
	}
	if e.onStack[node] {
		path := []string{}
		for i := len(e.stack) - 1; i >= 0; i-- {
			path = append([]string{e.res.Label(e.stack[i])}, path...)
			if e.stack[i] == node {
				break
			}
		}
		return value{}, fmt.Errorf("%w: variable references form a cycle: %s → %s; change one of these values so it no longer refers back",
			domain.ErrInvalid, strings.Join(path, " → "), e.res.Label(node))
	}
	owner, key, _ := strings.Cut(node, "/")
	var raw domain.Variable
	isTemplate, platSecret := true, false
	switch owner {
	case SharedOwner:
		raw = e.in.Doc.SharedVariables[key]
	default:
		r := e.in.Doc.Resources[owner]
		if r == nil {
			return value{}, nil
		}
		if v, ok := r.Variables[key]; ok {
			raw = v
		} else if ex, ok := Exports(r)[key]; ok {
			raw = domain.Variable{Value: ex.Template}
		} else {
			isTemplate, platSecret = false, platformSecret(key) // platform value: literal
			raw = domain.Variable{Value: e.platformOf(owner)[key]}
			if raw.Value == "" && kindOnly(key) {
				if e.in.Broken != nil {
					if why := e.in.Broken(owner); why != "" {
						return value{}, fmt.Errorf("%s has no value: %s", e.res.Label(node), why)
					}
				}
				e.warnings = append(e.warnings, fmt.Sprintf("%s is empty: the connection string of %s is off, is not reachable from outside (for a public one), or its key cannot be read. Its Settings say which, under Connection string; then deploy", e.res.Label(node), r.Name))
			}
		}
	}
	text, secret := raw.Value, platSecret
	if IsSealed(raw) {
		if e.in.Open == nil {
			return value{}, fmt.Errorf("sealed variable %s needs the secret store, which is not available", e.res.Label(node))
		}
		pt, err := e.in.Open(e.ctx, owner, key, raw.Value)
		if err != nil {
			return value{}, err
		}
		text, secret, isTemplate = pt, true, false // a sealed value is taken literally
	}
	if isTemplate {
		e.onStack[node] = true
		e.stack = append(e.stack, node)
		var b strings.Builder
		last := 0
		self := owner
		if owner == SharedOwner {
			self = ""
		}
		for _, ref := range Parse(text) {
			b.WriteString(text[last:ref.Start])
			last = ref.End
			if ref.Func != "" {
				b.WriteString(text[ref.Start:ref.End]) // expanded when staged; left as written if not
				e.warnings = append(e.warnings, fmt.Sprintf("%s: ${{ %s }} was not generated when it was staged; it is passed as written. Edit the variable to generate it", e.res.Label(node), ref.Raw))
				continue
			}
			to, _ := e.res.Resolve(self, ref)
			if to == "" {
				e.warnings = append(e.warnings, fmt.Sprintf("%s: ${{ %s }} does not match any variable, so it is empty. Check the name, or add the variable it points at", e.res.Label(node), ref.Raw))
				continue
			}
			v, err := e.eval(to)
			if err != nil {
				return value{}, err
			}
			b.WriteString(v.s)
			secret = secret || v.secret
		}
		b.WriteString(text[last:])
		text = b.String()
		e.stack = e.stack[:len(e.stack)-1]
		delete(e.onStack, node)
	}
	v := value{s: text, secret: secret}
	e.memo[node] = v
	return v, nil
}
