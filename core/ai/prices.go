package ai

// Model prices from models.dev (D120): the catalog at ai.prices.url is
// fetched once when Kild first starts (in the background; startup never
// waits), kept in the store so restarts reuse it, and fetched again when an
// admin presses Refresh prices (POST /v1/ai/prices/refresh) or every
// ai.prices.refresh (off, daily or weekly). Without it (no internet) nothing breaks: the
// model pickers just show no prices, and the status says why and the fix.
//
// Each provider instance maps to a models.dev provider by its base URL (the
// hosts below, else a provider whose catalog entry names that API URL), or by
// its component when it sets none; its models map by id. Unknown: no price.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lu2000luk/kild/core/config"
	"github.com/lu2000luk/kild/core/store"
	aiv1 "github.com/lu2000luk/kild/gen/kild/ai/v1"
)

var (
	SetPricesURL = config.NewString("ai.prices.url", "https://models.dev/api.json", config.GroupOf("AI"), config.IsAdvanced(),
		config.Desc("Model prices source", "Where the price notes in the model pickers come from: models.dev's catalog (https://models.dev/api.json) or a mirror serving the same JSON. Fetched when Kild first starts, then on Refresh prices in Settings → AI (POST /v1/ai/prices/refresh) or daily/weekly per ai.prices.refresh. Empty: never fetched (prices already fetched stay)."))
	SetPricesRefresh = config.NewEnum("ai.prices.refresh", "off", []string{"off", "daily", "weekly"}, config.GroupOf("AI"), config.IsAdvanced(),
		config.Desc("Model prices refresh", "Fetch the price catalog again on its own. off: only when Kild first starts and when an admin presses Refresh prices."))
	SetPricesRetry = config.NewDuration("ai.prices.retry_interval", time.Hour, config.UnitOf("ms"), config.Range(0, 7*24*3_600_000), config.StepOf(60_000),
		config.ZeroMeans("Only on Refresh prices"), config.GroupOf("AI"), config.IsAdvanced(),
		config.Desc("Model prices retry", "After a failed fetch (no internet, say), wait this long before trying again on its own. 0: only when an admin presses Refresh prices."))
	SetPricesTimeout = config.NewDuration("ai.prices.timeout", time.Minute, config.UnitOf("ms"), config.Range(1000, 600_000), config.GroupOf("AI"), config.IsAdvanced(),
		config.Desc("Model prices timeout", "How long one fetch of the price catalog may take."))
	SetPricesMaxBytes = config.NewInt("ai.prices.max_bytes", 64<<20, config.Range(1<<20, 1<<30), config.UnitOf("B"), config.GroupOf("AI"), config.IsAdvanced(),
		config.Desc("Model prices size limit", "The largest price catalog Kild downloads (models.dev's is about 7 MB); a larger answer is refused."))
)

// RecordPrices is the kind of the stored price catalog (one record, id "catalog").
const RecordPrices = "ai.prices"

// PriceStatus is where the prices stand.
type PriceStatus struct {
	Source    string     `json:"source" doc:"Where the prices in use came from; before the first fetch, ai.prices.url."`
	FetchedAt *time.Time `json:"fetchedAt,omitempty" doc:"When they were fetched; absent: never (no price notes yet)."`
	Providers int        `json:"providers" doc:"Providers with at least one priced model."`
	Models    int        `json:"models" doc:"Priced models."`
	Fetching  bool       `json:"fetching" doc:"A fetch is running now."`
	Error     string     `json:"error,omitempty" doc:"Why the last fetch failed, and the fix. Prices fetched before stay in use."`
	FailedAt  *time.Time `json:"failedAt,omitempty"`
}

// price is one model's list price in USD per million tokens.
type price struct {
	Name   string   `json:"name,omitempty"`
	In     float64  `json:"in"`
	Out    float64  `json:"out"`
	Inputs []string `json:"inputs,omitempty"` // modalities.input: text, image, pdf…
	// cost.cache_read and cost.cache_write; absent (catalogs stored before they
	// were kept, or not listed): input's price, so the cost errs high.
	CacheRead  *float64 `json:"cacheRead,omitempty"`
	CacheWrite *float64 `json:"cacheWrite,omitempty"`
}

type priceProvider struct {
	API    string           `json:"api,omitempty"`
	Models map[string]price `json:"models"`
}

// priceCatalog is what is stored: only the priced models, and only what Kild uses.
type priceCatalog struct {
	Source    string                   `json:"source"`
	FetchedAt time.Time                `json:"fetchedAt"`
	Providers map[string]priceProvider `json:"providers"`
}

type apiRef struct{ provider, path string }

// Prices keeps the catalog; safe for concurrent use.
type Prices struct {
	Config *config.Resolver
	Store  store.Store
	Log    *slog.Logger
	Client *http.Client // nil: a client with the default transport (HTTPS_PROXY honoured)
	Now    func() time.Time

	fetch  sync.Mutex // one download at a time
	mu     sync.RWMutex
	cat    *priceCatalog
	models map[string]map[string]price // provider → lower-case model id
	apis   map[string][]apiRef         // lower-case host[:port] of a provider's API URL
	status PriceStatus
}

func (p *Prices) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

// Status says where the prices stand.
func (p *Prices) Status() PriceStatus {
	p.mu.RLock()
	defer p.mu.RUnlock()
	st := p.status
	if p.cat == nil {
		st.Source = SetPricesURL.Get(p.Config, config.Instance)
	}
	return st
}

// use makes cat the catalog in use.
func (p *Prices) use(cat *priceCatalog) {
	models := map[string]map[string]price{}
	apis := map[string][]apiRef{}
	n := 0
	for id, pr := range cat.Providers {
		ms := make(map[string]price, len(pr.Models))
		for mid, m := range pr.Models {
			ms[strings.ToLower(mid)] = m
		}
		models[id] = ms
		n += len(ms)
		if u, err := url.Parse(pr.API); err == nil && u.Host != "" {
			h := strings.ToLower(u.Host)
			apis[h] = append(apis[h], apiRef{id, strings.TrimRight(u.Path, "/")})
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cat, p.models, p.apis = cat, models, apis
	at := cat.FetchedAt
	p.status.Source, p.status.FetchedAt, p.status.Providers, p.status.Models = cat.Source, &at, len(cat.Providers), n
}

// Load reads the stored catalog (none yet is not an error).
func (p *Prices) Load(ctx context.Context) error {
	rec, err := p.Store.GetRecord(ctx, RecordPrices, "catalog")
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	var cat priceCatalog
	if err := json.Unmarshal(rec.Data, &cat); err != nil {
		return fmt.Errorf("the stored model prices are unreadable (%w): press Refresh prices in Settings → AI to fetch them again", err)
	}
	p.use(&cat)
	return nil
}

// Run loads the stored catalog, fetches one when there is none, and keeps
// it fresh per ai.prices.refresh (off, daily or weekly) until ctx ends. Run it in a goroutine.
func (p *Prices) Run(ctx context.Context) {
	if err := p.Load(ctx); err != nil {
		p.Log.Warn("model prices", "err", err)
	}
	p.tick(ctx)
	t := time.NewTicker(time.Minute) // how often the intervals (settings, read each time) are checked
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			p.tick(ctx)
		}
	}
}

// tick fetches when due: never fetched, or older than the refresh interval,
// unless a fetch failed less than the retry interval ago.
func (p *Prices) tick(ctx context.Context) {
	st, now := p.Status(), p.now()
	if strings.TrimSpace(SetPricesURL.Get(p.Config, config.Instance)) == "" { // empty: off
		return
	}
	retry := SetPricesRetry.Get(p.Config, config.Instance)
	every := map[string]time.Duration{"daily": 24 * time.Hour, "weekly": 7 * 24 * time.Hour}[SetPricesRefresh.Get(p.Config, config.Instance)]
	switch {
	case st.FailedAt != nil && (retry <= 0 || now.Sub(*st.FailedAt) < retry):
	case st.FetchedAt == nil, every > 0 && now.Sub(*st.FetchedAt) >= every:
		if p.fetch.TryLock() {
			defer p.fetch.Unlock()
			if _, err := p.refresh(ctx); err != nil {
				p.Log.Warn("model prices not fetched; the pickers show no prices until they are", "err", err)
			}
		}
	}
}

// Refresh fetches the catalog now (waiting for one already running) and
// stores it. A failure keeps the prices in use and is in the status too.
func (p *Prices) Refresh(ctx context.Context) (PriceStatus, error) {
	p.fetch.Lock()
	defer p.fetch.Unlock()
	_, err := p.refresh(ctx)
	return p.Status(), err
}

func (p *Prices) refresh(ctx context.Context) (*priceCatalog, error) {
	p.mu.Lock()
	p.status.Fetching = true
	p.mu.Unlock()
	cat, err := p.download(ctx)
	if err == nil {
		var data []byte
		data, err = json.Marshal(cat)
		if err == nil {
			err = p.Store.PutRecord(ctx, &store.Record{Kind: RecordPrices, ID: "catalog", Scope: "instance", Data: data})
			if err != nil {
				err = fmt.Errorf("fetched the model prices but could not store them (%w): check the database, then press Refresh prices", err)
			}
		}
	}
	if err == nil {
		p.use(cat)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.status.Fetching = false
	if err != nil {
		at := p.now()
		p.status.Error, p.status.FailedAt = err.Error(), &at
		return nil, err
	}
	p.status.Error, p.status.FailedAt = "", nil
	return cat, nil
}

func (p *Prices) download(ctx context.Context) (*priceCatalog, error) {
	src := strings.TrimSpace(SetPricesURL.Get(p.Config, config.Instance))
	if src == "" {
		return nil, errors.New("ai.prices.url is empty, so model prices are off: set it to https://models.dev/api.json (or a mirror) in Settings → AI")
	}
	u, err := url.Parse(src)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return nil, fmt.Errorf("ai.prices.url %q is not an http(s) URL: set it to https://models.dev/api.json or a mirror of it in Settings → AI", src)
	}
	timeout := SetPricesTimeout.Get(p.Config, config.Instance)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, src, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "kild")
	cl := p.Client
	if cl == nil {
		cl = &http.Client{}
	}
	res, err := cl.Do(req)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, fmt.Errorf("%s did not answer within %s: check the server's internet access (set HTTPS_PROXY if it needs a proxy), or raise ai.prices.timeout", u.Host, timeout)
		}
		return nil, fmt.Errorf("could not reach %s (%v): check the server's internet access and DNS, set HTTPS_PROXY if it needs a proxy, or point ai.prices.url at a mirror", u.Host, err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s answered %s: check ai.prices.url (it should serve models.dev's api.json), or try again later", src, res.Status)
	}
	limit := int64(SetPricesMaxBytes.Get(p.Config, config.Instance))
	body, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("reading the price catalog from %s broke off (%v): try again", u.Host, err)
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("the price catalog at %s is larger than ai.prices.max_bytes (%d bytes): raise the limit in Settings → AI", src, limit)
	}
	provs, err := parsePrices(body)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", src, err)
	}
	return &priceCatalog{Source: src, FetchedAt: p.now().UTC(), Providers: provs}, nil
}

// parsePrices reads models.dev's api.json: providers by id, each with its API
// URL and models by id with cost.input/output in USD per million tokens.
// Entries it cannot read are skipped, so one odd entry never loses the rest.
func parsePrices(b []byte) (map[string]priceProvider, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, fmt.Errorf("the answer is not models.dev's catalog (%v): check ai.prices.url", err)
	}
	out := map[string]priceProvider{}
	for id, r := range raw {
		var pr struct {
			API    string                     `json:"api"`
			Models map[string]json.RawMessage `json:"models"`
		}
		if json.Unmarshal(r, &pr) != nil {
			continue
		}
		ms := map[string]price{}
		for mid, mr := range pr.Models {
			var m struct {
				Name string `json:"name"`
				Cost *struct {
					Input      *float64 `json:"input"`
					Output     *float64 `json:"output"`
					CacheRead  *float64 `json:"cache_read"`
					CacheWrite *float64 `json:"cache_write"`
				} `json:"cost"`
				Modalities struct {
					Input []string `json:"input"`
				} `json:"modalities"`
			}
			if json.Unmarshal(mr, &m) != nil || m.Cost == nil || m.Cost.Input == nil || m.Cost.Output == nil || *m.Cost.Input < 0 || *m.Cost.Output < 0 {
				continue
			}
			ms[mid] = price{Name: m.Name, In: *m.Cost.Input, Out: *m.Cost.Output, Inputs: m.Modalities.Input, CacheRead: nonNeg(m.Cost.CacheRead), CacheWrite: nonNeg(m.Cost.CacheWrite)}
		}
		if len(ms) > 0 {
			out[id] = priceProvider{API: pr.API, Models: ms}
		}
	}
	if len(out) == 0 {
		return nil, errors.New("it lists no model prices: check ai.prices.url points at models.dev's api.json or a mirror of it")
	}
	return out, nil
}

func nonNeg(v *float64) *float64 {
	if v == nil || *v < 0 {
		return nil
	}
	return v
}

// lookup is the models.dev price of model on an instance of component with
// config cfg (its baseUrl), in micro-dollars per million tokens.
func (p *Prices) lookup(component string, cfg json.RawMessage, model string) (Price, bool) {
	var c struct {
		BaseURL string `json:"baseUrl"`
	}
	_ = json.Unmarshal(cfg, &c)
	p.mu.RLock()
	defer p.mu.RUnlock()
	pr, ok := p.models[p.provider(component, c.BaseURL)][strings.ToLower(strings.TrimPrefix(model, "models/"))]
	if !ok {
		return Price{}, false
	}
	or := func(v *float64) float64 {
		if v == nil {
			return pr.In
		}
		return *v
	}
	return Price{Input: micros(pr.In), Output: micros(pr.Out), CacheWrite: micros(or(pr.CacheWrite)), CacheRead: micros(or(pr.CacheRead))}, true
}

// byComponent is the models.dev provider of an instance that sets no base URL.
var byComponent = map[string]string{"ai/openai": "openai", "ai/anthropic": "anthropic", "ai/openrouter": "openrouter", "ai/gemini": "google"}

// byHost names providers whose models.dev entry gives no API URL (they have their own SDK package).
var byHost = map[string]string{
	"api.openai.com": "openai", "api.anthropic.com": "anthropic", "generativelanguage.googleapis.com": "google",
	"openrouter.ai": "openrouter", "api.groq.com": "groq", "api.mistral.ai": "mistral", "api.x.ai": "xai",
	"api.together.xyz": "togetherai", "api.cerebras.ai": "cerebras", "api.deepinfra.com": "deepinfra",
	"api.perplexity.ai": "perplexity", "api.cohere.com": "cohere", "api.cohere.ai": "cohere",
}

// provider is the models.dev provider serving base (or component's when base is ""); "" when unknown. Hold mu.
func (p *Prices) provider(component, base string) string {
	if base == "" {
		return byComponent[component]
	}
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return ""
	}
	if id := byHost[strings.ToLower(u.Hostname())]; id != "" {
		return id
	}
	// A provider whose API URL base starts with; the longest wins. Else the only one on that host.
	refs := p.apis[strings.ToLower(u.Host)]
	path := strings.TrimRight(u.Path, "/")
	best, n := "", -1
	for _, r := range refs {
		if (path == r.path || strings.HasPrefix(path, r.path+"/")) && len(r.path) > n {
			best, n = r.provider, len(r.path)
		}
	}
	if best == "" && len(refs) == 1 {
		best = refs[0].provider
	}
	return best
}

// Annotate adds models.dev prices to the notes of caps, the capabilities of
// an instance of component with config cfg (its baseUrl and showPricing),
// and names and inputs (image, pdf) to models whose provider gave none. A
// price the provider gave itself (OpenRouter's live list) is kept.
func (p *Prices) Annotate(component string, cfg json.RawMessage, caps *aiv1.Capabilities) {
	if caps == nil {
		return
	}
	var c struct {
		BaseURL     string `json:"baseUrl"`
		ShowPricing *bool  `json:"showPricing"`
	}
	_ = json.Unmarshal(cfg, &c)
	p.mu.RLock()
	defer p.mu.RUnlock()
	ms := p.models[p.provider(component, c.BaseURL)]
	if ms == nil {
		return
	}
	show := c.ShowPricing == nil || *c.ShowPricing
	for _, m := range caps.Models {
		pr, ok := ms[strings.ToLower(strings.TrimPrefix(m.Id, "models/"))]
		if !ok {
			continue
		}
		if (m.DisplayName == "" || m.DisplayName == m.Id) && pr.Name != "" {
			m.DisplayName = pr.Name
		}
		if len(m.Inputs) == 0 {
			m.Inputs = pr.Inputs
		}
		if show {
			m.Note = withPrice(m.Note, PriceNote(pr.In, pr.Out))
		}
	}
}

// PriceNote writes USD per million tokens as "$3/M in · $15/M out" (or "free").
func PriceNote(in, out float64) string {
	if in == 0 && out == 0 {
		return "free"
	}
	f := func(v float64) string {
		return strings.TrimSuffix(strings.TrimRight(strconv.FormatFloat(v, 'f', 3, 64), "0"), ".")
	}
	return "$" + f(in) + "/M in · $" + f(out) + "/M out"
}

// withPrice puts price first in note, keeping the lifecycle words providers
// add and dropping the rest (an owner name, which a price replaces); a note
// that already holds a price is kept as is.
func withPrice(note, price string) string {
	keep := []string{price}
	for part := range strings.SplitSeq(note, " · ") {
		switch {
		case strings.HasPrefix(part, "$") || part == "free":
			return note
		case part == "deprecated" || part == "preview" || part == "experimental":
			keep = append(keep, part)
		}
	}
	return strings.Join(keep, " · ")
}
