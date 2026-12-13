// Package sim holds simulation helpers for fake components and demos: smooth
// noise for plausible metrics, and chaos switches that make a component crash
// or turn unhealthy on demand so the supervisor can be watched at work.
package sim

import (
	"context"
	"encoding/json"
	"errors"
	"hash/fnv"
	"math"
	"sync/atomic"
	"time"

	sdk "github.com/lu2000luk/kild/sdk/go"
)

// Seed turns any string (a handle, a wire) into a noise seed.
func Seed(s string) uint64 {
	h := fnv.New64a()
	h.Write([]byte(s))
	return h.Sum64()
}

func splitmix(x uint64) uint64 {
	x += 0x9e3779b97f4a7c15
	x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
	x = (x ^ (x >> 27)) * 0x94d049bb133111eb
	return x ^ (x >> 31)
}

func lattice(seed uint64, i int64) float64 {
	return float64(splitmix(seed^uint64(i))>>11) / float64(1<<53)
}

// Value1D is smooth value noise in [0,1]: random values on integer points,
// joined with a smootherstep curve. Continuous, so consecutive samples move
// gently instead of jumping like white noise.
func Value1D(seed uint64, x float64) float64 {
	i := math.Floor(x)
	f := x - i
	u := f * f * f * (f*(f*6-15) + 10)
	a, b := lattice(seed, int64(i)), lattice(seed, int64(i)+1)
	return a + (b-a)*u
}

// Smooth is fractal noise in [0,1] at time t: three octaves of Value1D, the
// slowest with the given period. Stateless, so a restarted fake reports the
// same curve it would have reported anyway.
func Smooth(seed uint64, t time.Time, period time.Duration) float64 {
	x := float64(t.UnixMilli()) / float64(period.Milliseconds())
	v, amp, norm := 0.0, 1.0, 0.0
	for o := 0; o < 3; o++ {
		v += amp * Value1D(seed+uint64(o)*7919, x)
		norm += amp
		x *= 2.13
		amp *= 0.5
	}
	return v / norm
}

// Bursty is Smooth with rare peaks: mostly low, occasionally high, like real load.
func Bursty(seed uint64, t time.Time, period time.Duration) float64 {
	base := Smooth(seed, t, period)
	spike := math.Pow(Smooth(seed^0xabcdef, t, period/3), 6) * 2
	return math.Min(1, 0.7*base+spike)
}

// ---- chaos ----

// Chaos is embedded in every fake's config under "chaos".
type Chaos struct {
	CrashOnStart      bool    `json:"crashOnStart"`
	CrashAfterSeconds float64 `json:"crashAfterSeconds"`
	Unhealthy         bool    `json:"unhealthy"`
}

// ChaosSchema is the "chaos" property every fake adds to its instance schema.
const ChaosSchema = `{
  "type": "object",
  "title": "Chaos",
  "description": "Make this fake misbehave, to watch the supervisor react.",
  "x-ui": {"group": "Chaos", "advanced": true, "order": 1000},
  "properties": {
    "crashOnStart": {"type": "boolean", "default": false, "title": "Crash on start",
      "description": "Crash right after every Configure. The supervisor backs off, then marks the instance Degraded.", "x-ui": {"widget": "switch"}},
    "crashAfterSeconds": {"type": "number", "default": 0, "minimum": 0, "maximum": 86400, "title": "Crash after",
      "description": "Crash this many seconds after starting. 0 never crashes.", "x-ui": {"unit": "s"}},
    "unhealthy": {"type": "boolean", "default": false, "title": "Fail health checks",
      "description": "Report NOT_SERVING so the host restarts the component.", "x-ui": {"widget": "switch"}}
  }
}`

// WithChaos adds the chaos property to an instance schema.
func WithChaos(schema string) []byte {
	var doc map[string]any
	if err := json.Unmarshal([]byte(schema), &doc); err != nil {
		panic("sim: bad schema: " + err.Error())
	}
	var chaos any
	_ = json.Unmarshal([]byte(ChaosSchema), &chaos)
	props, _ := doc["properties"].(map[string]any)
	if props == nil {
		props = map[string]any{}
		doc["properties"] = props
	}
	props["chaos"] = chaos
	out, _ := json.Marshal(doc)
	return out
}

// Chaotic applies Chaos settings to a running fake.
type Chaotic struct {
	env   *sdk.Env
	cfg   atomic.Pointer[Chaos]
	timer *time.Timer
}

func NewChaotic(env *sdk.Env) *Chaotic { return &Chaotic{env: env} }

// Apply is called after each Configure.
func (c *Chaotic) Apply(cfg Chaos) {
	c.cfg.Store(&cfg)
	if c.timer != nil {
		c.timer.Stop()
	}
	if cfg.CrashOnStart {
		c.env.Crash("chaos.crashOnStart")
		return
	}
	if cfg.CrashAfterSeconds > 0 {
		c.timer = time.AfterFunc(time.Duration(cfg.CrashAfterSeconds*float64(time.Second)), func() {
			c.env.Crash("chaos.crashAfterSeconds")
		})
	}
}

// Health is a Plugin.Health hook.
func (c *Chaotic) Health(context.Context) error {
	if cfg := c.cfg.Load(); cfg != nil && cfg.Unhealthy {
		return errors.New("chaos.unhealthy is on")
	}
	return nil
}

// Stop cancels a pending crash (Plugin.Close).
func (c *Chaotic) Stop() {
	if c.timer != nil {
		c.timer.Stop()
	}
}
