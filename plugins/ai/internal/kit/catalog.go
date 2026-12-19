package kit

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	aiv1 "github.com/lu2000luk/kild/gen/kild/ai/v1"
	componentv1 "github.com/lu2000luk/kild/gen/kild/component/v1"
)

// Model is one model as a provider describes it.
type Model struct {
	ID      string
	Name    string
	Context uint64
	MaxOut  uint64
	Effort  []string // its native effort levels, lowest first; nil: the instance's
	Note    string   // shown under the name in the model dropdown (pricing, owner)
	Inputs  []string // what it takes: "text", "image", "pdf"; nil: unknown (Kild fills it from models.dev)
	// NoWebSearch: the provider's model list says it has no web search.
	NoWebSearch bool
}

// Multimodal is the input of models that read images and PDFs besides text.
var Multimodal = []string{"text", "image", "pdf"}

// Lister lists the models key may use, from the provider's API.
type Lister func(ctx context.Context, key string) ([]Model, error)

// Source is what one instance (or an unsaved form) offers, from its config.
type Source struct {
	Where
	Provider      string  // Capabilities.provider
	Static        []Model // the configured list, else the built-in fallback
	Pinned        bool    // the admin listed the models: the live list never replaces them
	DefaultModel  string
	DefaultEffort string
	Levels        []string // effort levels of models that state none
	NeedsKey      bool
	NoKey         string                                      // why it cannot answer without a key, and the fix
	NoModel       string                                      // why it cannot answer without a model, and the fix
	Key           string                                      // the instance key (only a fingerprint is kept)
	List          Lister                                      // nil: model listing is off
	CheckKey      func(ctx context.Context, key string) error // when listing alone does not prove the key
	TTL           time.Duration
	ListTimeout   time.Duration
	Context       uint64 // for models whose size nobody states
	MaxOut        uint64
	PromptCaching bool
	ExactCount    bool
	// WebSearch says whether a model can use the provider's own web search on
	// this instance; nil: none can.
	WebSearch func(m Model) bool
}

// Catalog caches one instance's live model list.
type Catalog struct {
	mu   sync.Mutex
	id   string
	at   time.Time
	live []Model
	busy bool
}

func identity(s *Source, key string) string {
	h := sha256.Sum256([]byte(s.Base + "\x00" + key))
	return hex.EncodeToString(h[:8])
}

func (c *Catalog) cached(s *Source) ([]Model, bool, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.live == nil || c.id != identity(s, s.Key) {
		return nil, false, false
	}
	return c.live, true, time.Since(c.at) < s.TTL
}

func (c *Catalog) store(s *Source, key string, ms []Model) {
	c.mu.Lock()
	c.id, c.at, c.live = identity(s, key), time.Now(), ms
	c.mu.Unlock()
}

func (c *Catalog) fetch(ctx context.Context, s *Source, key string) ([]Model, error) {
	if s.ListTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, s.ListTimeout)
		defer cancel()
	}
	ms, err := s.List(ctx, key)
	if err != nil {
		return nil, err
	}
	if len(ms) == 0 {
		return nil, &Error{Status: 200, Code: connect.CodeFailedPrecondition, Msg: fmt.Sprintf("%s listed no usable models for this key: check the key's project or permissions, or set Models on this %s instance", s.at(), s.Kind)}
	}
	if key == s.Key {
		c.store(s, key, ms)
	}
	return ms, nil
}

// refreshSoon lists in the background, once at a time; the hot path never waits.
func (c *Catalog) refreshSoon(s Source) {
	if s.List == nil || (s.NeedsKey && s.Key == "") {
		return
	}
	c.mu.Lock()
	if c.busy {
		c.mu.Unlock()
		return
	}
	c.busy = true
	c.mu.Unlock()
	go func() {
		defer func() { c.mu.Lock(); c.busy = false; c.mu.Unlock() }()
		ctx, cancel := context.WithTimeout(context.Background(), max(s.ListTimeout, 5*time.Second))
		defer cancel()
		_, _ = c.fetch(ctx, &s, s.Key)
	}()
}

// Models is the hot-path list: the cached live list (refreshed in the
// background once stale), else the static one. live says which.
func (c *Catalog) Models(s Source) (ms []Model, live bool) {
	if s.Pinned || s.List == nil {
		return s.Static, false
	}
	cached, ok, fresh := c.cached(&s)
	if !fresh {
		c.refreshSoon(s)
	}
	if ok {
		return cached, true
	}
	return s.Static, false
}

// Lookup finds id in the hot-path list, then the static one.
func (c *Catalog) Lookup(s Source, id string) (Model, bool) {
	ms, _ := c.Models(s)
	for _, list := range [][]Model{ms, s.Static} {
		for _, m := range list {
			if m.ID == id {
				return m, true
			}
		}
	}
	return Model{}, false
}

// Effort maps want (or the instance default) onto model's native levels.
func (c *Catalog) Effort(s Source, model, want string) string {
	if want == "" {
		want = s.DefaultEffort
	}
	levels := s.Levels
	if m, ok := c.Lookup(s, model); ok && m.Effort != nil {
		if len(m.Effort) == 0 {
			return "" // the model has no effort control: sending one would be refused
		}
		levels = m.Effort
	}
	return MapEffort(want, levels)
}

// Caps answers GetCapabilities. refresh asks the API now (failures come back
// as available false with the reason); userKey is a user's own key.
func (c *Catalog) Caps(ctx context.Context, s Source, refresh bool, userKey string) *aiv1.Capabilities {
	caps := &aiv1.Capabilities{Provider: s.Provider, PromptCaching: s.PromptCaching, ExactTokenCount: s.ExactCount, DefaultEffort: s.DefaultEffort, Available: true}
	key := userKey
	if key == "" {
		key = s.Key
	}
	models, problem := s.Static, ""
	switch {
	case s.NeedsKey && key == "":
		problem = s.NoKey
	case refresh:
		if s.CheckKey != nil {
			if err := s.CheckKey(ctx, key); err != nil {
				problem = err.Error()
				break
			}
		}
		if s.List != nil {
			ms, err := c.fetch(ctx, &s, key)
			if err != nil {
				problem = err.Error()
				break
			}
			caps.ModelsLive = true
			if !s.Pinned {
				models = ms
			}
		}
	default:
		models, caps.ModelsLive = c.Models(s)
	}
	caps.DefaultModel = s.DefaultModel
	if caps.DefaultModel == "" && len(models) > 0 {
		caps.DefaultModel = models[0].ID
	}
	if problem == "" && caps.DefaultModel == "" {
		problem = s.NoModel
	}
	if caps.DefaultModel != "" && !slices.ContainsFunc(models, func(m Model) bool { return m.ID == caps.DefaultModel }) {
		m, ok := c.Lookup(s, caps.DefaultModel)
		if !ok {
			m = Model{ID: caps.DefaultModel}
		}
		models = append(slices.Clip(models), m)
	}
	for _, m := range models {
		levels := m.Effort
		if levels == nil {
			levels = s.Levels
		}
		caps.Models = append(caps.Models, &aiv1.Model{Id: m.ID, DisplayName: or(m.Name, m.ID), ContextTokens: nz(m.Context, s.Context),
			MaxOutputTokens: nz(m.MaxOut, s.MaxOut), Tools: true, IsDefault: m.ID == caps.DefaultModel, EffortLevels: slices.Clone(levels), Note: m.Note,
			Inputs: slices.Clone(m.Inputs), WebSearch: s.WebSearch != nil && s.WebSearch(m)})
		if m.ID == caps.DefaultModel {
			caps.EffortLevels = slices.Clone(levels)
			caps.WebSearch = s.WebSearch != nil && s.WebSearch(m)
		}
	}
	if caps.EffortLevels == nil && caps.DefaultModel == "" {
		caps.EffortLevels = slices.Clone(s.Levels)
	}
	if problem != "" {
		caps.Available, caps.UnavailableReason = false, problem
	}
	return caps
}

func or(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func nz(a, b uint64) uint64 {
	if a != 0 {
		return a
	}
	return b
}

// Tokens writes a token count the short way: 1M, 128K, 8192.
func Tokens(n uint64) string {
	switch {
	case n >= 1_000_000 && n%100_000 == 0:
		return strings.TrimSuffix(fmt.Sprintf("%.1f", float64(n)/1e6), ".0") + "M"
	case n >= 1000:
		return fmt.Sprintf("%dK", (n+500)/1000)
	}
	return fmt.Sprint(n)
}

// Test runs "Test connection": reach the API, key accepted, models listed,
// default model offered, each step timed.
func (c *Catalog) Test(ctx context.Context, s Source) *componentv1.TestConfigResponse {
	var steps []*componentv1.TestStep
	add := func(name string, start time.Time, err error, okMsg string) bool {
		st := &componentv1.TestStep{Name: name, Ok: err == nil, Message: okMsg, DurationMs: time.Since(start).Milliseconds()}
		if err != nil {
			st.Message = err.Error()
		}
		steps = append(steps, st)
		return err == nil
	}
	summary := ""
	done := func() *componentv1.TestConfigResponse {
		res := &componentv1.TestConfigResponse{Ok: true, Message: summary, Steps: steps}
		for _, st := range steps {
			if !st.Ok {
				res.Ok, res.Message = false, st.Message
				return res
			}
		}
		if res.Message == "" {
			res.Message = steps[len(steps)-1].Message
		}
		return res
	}
	// reached/keyed split one failed call into the steps it got through.
	split := func(start time.Time, err error) {
		var ke *Error
		if !errors.As(err, &ke) || ke.Status == 0 {
			add("Reach "+s.Name, start, err, "")
			return
		}
		add("Reach "+s.Name, start, nil, fmt.Sprintf("%s answered", s.Base))
		if ke.Code == connect.CodePermissionDenied {
			add("API key accepted", start, err, "")
			return
		}
		add("API key accepted", start, nil, "")
		add("List models", start, err, "")
	}
	start := time.Now()
	if s.NeedsKey && s.Key == "" {
		add("API key", start, errors.New(s.NoKey), "")
		return done()
	}
	keyed := false
	if s.CheckKey != nil {
		if err := s.CheckKey(ctx, s.Key); err != nil {
			split(start, err)
			return done()
		}
		add("Reach "+s.Name, start, nil, s.Base+" answered")
		add("API key accepted", start, nil, "")
		keyed = true
	}
	var listed []Model
	if s.List == nil {
		add("List models", start, nil, "Listing is off (listModels): the configured models are used")
	} else {
		start = time.Now()
		ms, err := c.fetch(ctx, &s, s.Key)
		if err != nil {
			if keyed {
				add("List models", start, err, "")
			} else {
				split(start, err)
			}
			return done()
		}
		if !keyed {
			add("Reach "+s.Name, start, nil, s.Base+" answered")
			if s.Key != "" {
				add("API key accepted", start, nil, "")
			}
		}
		listed = ms
		add("List models", start, nil, fmt.Sprintf("%d models", len(ms)))
	}
	start = time.Now()
	def := s.DefaultModel
	switch {
	case def == "" && len(listed) > 0:
		add("Default model", start, nil, "None set: "+listed[0].ID+" will be used")
	case def == "" && len(s.Static) > 0:
		add("Default model", start, nil, "None set: "+s.Static[0].ID+" will be used")
	case def == "":
		add("Default model", start, errors.New(s.NoModel), "")
	case listed != nil && !slices.ContainsFunc(listed, func(m Model) bool { return m.ID == def }):
		add("Default model", start, fmt.Errorf("%s does not offer %q to this key (it lists %d models): pick one in Default model on this %s instance", s.at(), def, len(listed), s.Kind), "")
	default:
		add("Default model", start, nil, def+" is offered")
	}
	n := len(listed)
	if listed == nil {
		n = len(s.Static)
	}
	summary = fmt.Sprintf("Connected to %s: %d models, default %s", s.at(), n, or(def, "the first"))
	return done()
}

// Options fills the default-model dropdown: the live list when it can be
// had, else the static one with the reason, plus the typed text as is.
func (c *Catalog) Options(ctx context.Context, s Source, query string) []*componentv1.Option {
	var out []*componentv1.Option
	ms, group := s.Static, "Built-in list"
	if s.Pinned {
		group = "Configured models"
	} else if s.List != nil && (!s.NeedsKey || s.Key != "") {
		cached, ok, fresh := c.cached(&s)
		if ok && fresh {
			ms, group = cached, "Live from "+s.Name
		} else if live, err := c.fetch(ctx, &s, s.Key); err == nil {
			ms, group = live, "Live from "+s.Name
		} else {
			out = append(out, &componentv1.Option{Label: "Could not list models live", Disabled: true, DisabledReason: err.Error(), Group: group})
		}
	}
	q := strings.ToLower(strings.TrimSpace(query))
	exact := false
	for _, m := range ms {
		if q != "" && !strings.Contains(strings.ToLower(m.ID+" "+m.Name), q) {
			continue
		}
		exact = exact || strings.EqualFold(m.ID, q)
		var desc []string
		if n := nz(m.Context, s.Context); n > 0 {
			desc = append(desc, Tokens(n)+" context")
		}
		if m.Note != "" {
			desc = append(desc, m.Note)
		}
		if m.Name != "" && m.Name != m.ID {
			desc = append([]string{m.ID}, desc...)
		}
		out = append(out, &componentv1.Option{Value: m.ID, Label: or(m.Name, m.ID), Description: strings.Join(desc, " · "), Group: group})
	}
	if q != "" && !exact {
		out = append(out, &componentv1.Option{Value: strings.TrimSpace(query), Label: strings.TrimSpace(query), Description: "Use this model name as typed", Group: "Custom"})
	}
	return out
}
