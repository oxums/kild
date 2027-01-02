// Package nodematch decides which machines have what something needs, and which
// of them is the best (docs/39-several-nodes.md part 4, D514). Router rules,
// workflow steps, crons and Where it runs share its language.
//
//   - Needs is that language, as it is saved and as people write it.
//   - Match picks machines from numbers it is given. No clock, no I/O.
//   - Meter turns what machines report into those numbers.
//   - Book keeps what running work asked for, so that two that ask in the same
//     moment do not both get the last free machine.
package nodematch

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/oxums/kild/core/hostmem"
)

// Needs say which machines will do, and which of those is better.
type Needs struct {
	Required []Need  `json:"required,omitempty" nullable:"false" doc:"What a machine has to have: all of it."`
	Prefers  []Wish  `json:"prefers,omitempty" nullable:"false" doc:"What sorts the machines that do. The first entry that makes a real difference decides, then the next. An entry is a wish, written like a need, or the name of a measurement, of which more is better."`
	Options  Options `json:"preferOptions,omitzero"`
}

// Options of Prefers.
type Options struct {
	Default           string `json:"default,omitempty" enum:"roundrobin,random,fewestSteps" doc:"What decides between machines that are as good. Empty: roundrobin, the one that was chosen longest ago."`
	ResourcesFreeType string `json:"resourcesFreeType,omitempty" enum:"percentage,amount" doc:"Compare free resources by their share of the machine, or by amount. Empty: percentage."`
	Significant       string `json:"significant,omitempty" maxLength:"20" example:"10%" doc:"A smaller difference counts as equal: percent, or with resourcesFreeType amount also an amount like 1gb. Empty: 10%."`
	Wait              string `json:"wait,omitempty" maxLength:"20" example:"10m" doc:"How long to wait when no machine fits now. Empty: nodes.match.wait."`
	IfNone            string `json:"ifNone,omitempty" enum:"fail,any" doc:"What happens after that. any: required does not count any more. Empty: fail."`
}

// Types of needs.
const (
	TypeRAM    = "ram"
	TypeCPU    = "cpu"
	TypeGPU    = "gpu"
	TypeDisk   = "disk"
	TypeLoad   = "load"
	TypeNode   = "node"
	TypeRegion = "region"
	TypeLabel  = "label"
	TypeNear   = "near"
	TypeStep   = "step"
)

// Need is one thing a machine has to have, or had better have.
type Need struct {
	Type        string `json:"type" enum:"ram,cpu,gpu,disk,load,node,region,label,near,step"`
	Amount      Amount `json:"amount,omitempty" doc:"ram: how much."`
	IncludeSwap bool   `json:"includeSwap,omitempty" doc:"ram: swap counts too."`
	Of          string `json:"of,omitempty" enum:"free,total" doc:"ram, cpu: of what is free (when empty), or of all it has."`
	Cores       Amount `json:"cores,omitempty" doc:"cpu: how many."`
	Arch        string `json:"arch,omitempty" maxLength:"20" example:"arm64" doc:"cpu: the kind of processor."`
	Status      string `json:"status,omitempty" enum:"available,any" doc:"gpu: a card that is free (when empty), or any."`
	Model       string `json:"model,omitempty" maxLength:"100" example:"RTX 4090" doc:"gpu: which one."`
	Memory      Amount `json:"memory,omitempty" doc:"gpu: what each card has."`
	Count       Amount `json:"count,omitempty" doc:"gpu: how many. Empty: 1."`
	Free        Amount `json:"free,omitempty" doc:"disk: how much is free."`
	Kind        string `json:"kind,omitempty" enum:"ssd,hdd" doc:"disk."`
	Volume      string `json:"volume,omitempty" maxLength:"100" doc:"disk: free in this volume. Empty: on the disk where volumes are."`
	Below       string `json:"below,omitempty" maxLength:"10" example:"70%" doc:"load: how busy the processor may be."`
	Is          Names  `json:"is,omitempty" doc:"node, region, label: this one. A list: any of them."`
	Not         Names  `json:"not,omitempty" doc:"node, region, label, step: not this one. A list: none of them."`
	Service     string `json:"service,omitempty" maxLength:"100" doc:"near: the service or volume whose machine it has to be."`
	Same        string `json:"same,omitempty" maxLength:"200" doc:"step: on the machine that did this step."`
}

// fields are the ones that go with each type, and those of which it needs one.
var fields = map[string]struct{ all, one []string }{
	TypeRAM:    {[]string{"amount", "includeSwap", "of"}, []string{"amount"}},
	TypeCPU:    {[]string{"cores", "of", "arch"}, []string{"cores", "arch"}},
	TypeGPU:    {[]string{"status", "model", "memory", "count"}, nil},
	TypeDisk:   {[]string{"free", "kind", "volume"}, []string{"free", "kind"}},
	TypeLoad:   {[]string{"below"}, []string{"below"}},
	TypeNode:   {[]string{"is", "not"}, []string{"is", "not"}},
	TypeRegion: {[]string{"is", "not"}, []string{"is", "not"}},
	TypeLabel:  {[]string{"is", "not"}, []string{"is", "not"}},
	TypeNear:   {[]string{"service"}, []string{"service"}},
	TypeStep:   {[]string{"same", "not"}, []string{"same", "not"}},
}

// Types are the types of needs, in the order people are shown them.
var Types = []string{TypeRAM, TypeCPU, TypeGPU, TypeDisk, TypeLoad, TypeNode, TypeRegion, TypeLabel, TypeNear, TypeStep}

// UnmarshalJSON refuses fields that do not exist: a need with a typing error in it would be met by every machine.
func (n *Need) UnmarshalJSON(b []byte) error {
	type plain Need
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	return d.Decode((*plain)(n))
}

// Amount is a size or a number with its bounds, as it was written: "5gb+", "5gb-",
// "5gb..20gb". Without a sign it means at least. In JSON it may be a number too.
type Amount string

// UnmarshalJSON also takes a number.
func (a *Amount) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] != '"' && string(b) != "null" {
		var n float64
		if err := json.Unmarshal(b, &n); err != nil {
			return err
		}
		*a = Amount(strconv.FormatFloat(n, 'f', -1, 64))
		return nil
	}
	return json.Unmarshal(b, (*string)(a))
}

// Schema says that both are fine.
func (Amount) Schema(huma.Registry) *huma.Schema {
	most := 50
	return &huma.Schema{OneOf: []*huma.Schema{{Type: huma.TypeString, MaxLength: &most}, {Type: huma.TypeNumber}},
		Description: `"5gb+" or "5gb": at least. "5gb-": at most. "5gb..20gb": between. Units count in 1024.`}
}

// Names are one name or several; in JSON a single one needs no list.
type Names []string

// UnmarshalJSON also takes a single name.
func (n *Names) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] == '"' {
		*n = Names{""}
		return json.Unmarshal(b, &(*n)[0])
	}
	return json.Unmarshal(b, (*[]string)(n))
}

// MarshalJSON writes a single name without a list.
func (n Names) MarshalJSON() ([]byte, error) {
	if len(n) == 1 {
		return json.Marshal(n[0])
	}
	return json.Marshal([]string(n))
}

// Schema says that both are fine.
func (Names) Schema(huma.Registry) *huma.Schema {
	most, many := 200, 50
	one := &huma.Schema{Type: huma.TypeString, MaxLength: &most}
	return &huma.Schema{OneOf: []*huma.Schema{one, {Type: huma.TypeArray, Items: one, MaxItems: &many}}}
}

// Wish is an entry of Prefers: a need that should be met, or a measurement.
type Wish struct {
	Measure string
	Need    *Need
}

// UnmarshalJSON reads either.
func (w *Wish) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] == '"' {
		return json.Unmarshal(b, &w.Measure)
	}
	w.Need = &Need{}
	return json.Unmarshal(b, w.Need)
}

// MarshalJSON writes either.
func (w Wish) MarshalJSON() ([]byte, error) {
	if w.Need != nil {
		return json.Marshal(w.Need)
	}
	return json.Marshal(w.Measure)
}

// Schema says that both are fine.
func (Wish) Schema(r huma.Registry) *huma.Schema {
	names := make([]any, len(Measurements))
	for i, m := range Measurements {
		names[i] = m
	}
	return &huma.Schema{OneOf: []*huma.Schema{{Type: huma.TypeString, Enum: names}, r.Schema(reflect.TypeFor[Need](), true, "Need")}}
}

// count reads a plain number that is not negative.
func count(s string) (float64, bool) {
	n, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	return n, err == nil && n >= 0 && !math.IsInf(n, 0) && !math.IsNaN(n)
}

// whole reads a number of things.
func whole(s string) (float64, bool) {
	n, ok := count(s)
	return n, ok && n == math.Trunc(n)
}

func bytesOf(s string) (float64, bool) {
	n, ok := hostmem.ParseSize(s)
	return float64(n), ok
}

// bounds reads an amount. Nothing written: everything is in it.
func (a Amount) bounds(one func(string) (float64, bool)) (lo, hi float64, ok bool) {
	s := strings.TrimSpace(string(a))
	hi = math.Inf(1)
	if s == "" {
		return 0, hi, true
	}
	if from, to, is := strings.Cut(s, ".."); is {
		var ok2 bool
		lo, ok = one(from)
		hi, ok2 = one(to)
		return lo, hi, ok && ok2 && lo <= hi
	}
	if most, is := strings.CutSuffix(s, "-"); is {
		hi, ok = one(most)
		return 0, hi, ok
	}
	lo, ok = one(strings.TrimSuffix(s, "+"))
	return lo, hi, ok
}

// percent reads "70%".
func percent(s string) (float64, bool) {
	n, is := strings.CutSuffix(strings.TrimSpace(s), "%")
	v, ok := count(n)
	return v, is && ok && v <= 100
}

// processor is an architecture as Go names it, for what people write.
func processor(s string) string {
	switch s = strings.ToLower(strings.TrimSpace(s)); s {
	case "x86-64", "x86_64", "x64", "intel", "amd":
		return "amd64"
	case "aarch64", "arm", "arm64/v8":
		return "arm64"
	}
	return s
}

// Problem is something wrong with Needs.
type Problem struct {
	Path    string `json:"path" example:"required/0/amount"`
	Message string `json:"message"`
}

// Known is what there is, by id and by name, for Check. What is nil is not checked.
type Known struct {
	Nodes, Regions []string
	Services       []string // and volumes
	Volumes        []string
	Most           int // entries in each list; 0: no limit
}

// Empty reports whether nothing is asked for.
func (n Needs) Empty() bool { return len(n.Required) == 0 && len(n.Prefers) == 0 }

// Check is what is wrong with n. A label nobody has yet is no mistake: Match says that none fits.
func (n Needs) Check(k Known) []Problem {
	var out []Problem
	say := func(path, format string, a ...any) { out = append(out, Problem{path, fmt.Sprintf(format, a...)}) }
	cards := 0
	for list, size := range map[string]int{"required": len(n.Required), "prefers": len(n.Prefers)} {
		if k.Most > 0 && size > k.Most {
			say(list, "%d entries, and at most %d are allowed (nodes.match.max_entries)", size, k.Most)
			return out
		}
	}
	for i := range n.Required {
		n.Required[i].check(fmt.Sprintf("required/%d", i), k, say)
		if n.Required[i].Type == TypeGPU && n.Required[i].Status != "any" {
			if cards++; cards == 2 {
				say(fmt.Sprintf("required/%d", i), "There are two needs for a free GPU, and it is not clear whether one card may be both. Write them as one, with count, model and memory")
			}
		}
	}
	for i, w := range n.Prefers {
		path := fmt.Sprintf("prefers/%d", i)
		switch {
		case w.Need != nil:
			w.Need.check(path, k, say)
		case !slices.Contains(Measurements, w.Measure):
			say(path, "There is no measurement %q. There are: %s", w.Measure, strings.Join(Measurements, ", "))
		case slices.IndexFunc(n.Prefers, func(o Wish) bool { return o.Need == nil && o.Measure == w.Measure }) < i:
			say(path, "%s is in the list twice. Only the first one can decide, so take this one out", w.Measure)
		}
	}
	o := n.Options
	one := func(field, v string, of ...string) {
		if v != "" && !slices.Contains(of, v) {
			say("preferOptions/"+field, "%q is not possible here. Choose one of: %s", v, strings.Join(of, ", "))
		}
	}
	one("default", o.Default, "roundrobin", "random", "fewestSteps")
	one("resourcesFreeType", o.ResourcesFreeType, "percentage", "amount")
	one("ifNone", o.IfNone, "fail", "any")
	if _, ok := percent(o.Significant); o.Significant != "" && !ok {
		switch _, size := bytesOf(o.Significant); {
		case !size:
			say("preferOptions/significant", "%q is no difference. Write percent like 10%%, or an amount like 1gb", o.Significant)
		case o.ResourcesFreeType != "amount":
			say("preferOptions/significant", "%s is an amount, and machines are compared by percentage here. Set resourcesFreeType to amount, or write percent like 10%%", o.Significant)
		}
	}
	if d, err := time.ParseDuration(o.Wait); o.Wait != "" && (err != nil || d < 0) {
		say("preferOptions/wait", "%q is no time. Write it like 30s, 10m or 2h", o.Wait)
	}
	return out
}

// given are the names of the fields that have a value.
func (n *Need) given() []string {
	b, _ := json.Marshal(n) // plain
	var m map[string]json.RawMessage
	_ = json.Unmarshal(b, &m)
	delete(m, "type")
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func (n *Need) check(path string, k Known, say func(path, format string, a ...any)) {
	f, ok := fields[n.Type]
	if !ok {
		say(path+"/type", "There is no need of the type %q. There are: %s", n.Type, strings.Join(Types, ", "))
		return
	}
	given := n.given()
	for _, g := range given {
		if !slices.Contains(f.all, g) {
			say(path+"/"+g, "%s does not go with %s, which has: %s", g, n.Type, strings.Join(f.all, ", "))
		}
	}
	if len(f.one) > 0 && !slices.ContainsFunc(f.one, func(s string) bool { return slices.Contains(given, s) }) {
		say(path, "%s needs %s", n.Type, strings.Join(f.one, " or "))
	}
	amount := func(field string, a Amount, one func(string) (float64, bool), like string) {
		lo, hi, ok := a.bounds(one)
		if from, to, _ := strings.Cut(string(a), ".."); !ok && lo > hi {
			say(path+"/"+field, "%s goes from more to less. Write the smaller one first: %s..%s", string(a), strings.TrimSpace(to), strings.TrimSpace(from))
		} else if !ok {
			say(path+"/"+field, "%q is no amount. Write at least, at most or between, like %s", string(a), like)
		}
	}
	amount("amount", n.Amount, bytesOf, "5gb+, 5gb- or 5gb..20gb")
	amount("memory", n.Memory, bytesOf, "16gb+, 16gb- or 16gb..24gb")
	amount("free", n.Free, bytesOf, "50gb+, 50gb- or 50gb..200gb")
	amount("cores", n.Cores, count, "4+, 4- or 4..8")
	if _, most, ok := n.Count.bounds(whole); n.Count != "" && (!ok || most < 1) {
		say(path+"/count", "%q is no number of GPUs. Write at least, at most or between, in whole numbers from 1 on, like 1, 2+ or 1..2", string(n.Count))
	}
	if _, ok := percent(n.Below); n.Below != "" && !ok {
		say(path+"/below", "%q is no share. Write percent like 70%%", n.Below)
	}
	one := func(field, v string, of ...string) {
		if v != "" && !slices.Contains(of, v) {
			say(path+"/"+field, "%q is not possible here. Choose one of: %s", v, strings.Join(of, ", "))
		}
	}
	one("of", n.Of, "free", "total")
	one("status", n.Status, "available", "any")
	one("kind", n.Kind, "ssd", "hdd")
	one("arch", processor(n.Arch), "amd64", "arm64", "riscv64")
	if n.Volume != "" && n.Free == "" {
		say(path+"/volume", "Say how much has to be free in it, like free: 10gb+")
	}
	exists := func(field, what string, names Names, have []string) {
		for _, x := range names {
			if strings.TrimSpace(x) == "" {
				say(path+"/"+field, "A name is empty. Write one, or take it out")
			} else if have != nil && !slices.Contains(have, x) {
				say(path+"/"+field, "There is no %s %q. There are: %s", what, x, firstOf(strings.Join(have, ", "), "none"))
			}
		}
	}
	if n.Volume != "" {
		exists("volume", "volume", Names{n.Volume}, k.Volumes)
	}
	switch n.Type {
	case TypeNode:
		exists("is", "node", n.Is, k.Nodes)
		exists("not", "node", n.Not, k.Nodes)
	case TypeRegion:
		exists("is", "region", n.Is, k.Regions)
		exists("not", "region", n.Not, k.Regions)
	case TypeLabel, TypeStep:
		exists("is", "label", n.Is, nil)
		exists("not", n.Type, n.Not, nil)
	case TypeNear:
		if n.Service != "" {
			exists("service", "service or volume", Names{n.Service}, k.Services)
		}
	}
}

func firstOf(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// Rename is a copy with other names for nodes and for services and volumes: ids before it is saved,
// so that it outlives a new name, and names before it is shown. What is unknown stays as it is.
func (n Needs) Rename(node, service func(string) string) Needs {
	each := func(x Need) Need {
		x.Is, x.Not = slices.Clone(x.Is), slices.Clone(x.Not)
		if x.Type == TypeNode {
			for i := range x.Is {
				x.Is[i] = node(x.Is[i])
			}
			for i := range x.Not {
				x.Not[i] = node(x.Not[i])
			}
		}
		if x.Service != "" {
			x.Service = service(x.Service)
		}
		if x.Volume != "" {
			x.Volume = service(x.Volume)
		}
		return x
	}
	n.Required, n.Prefers = slices.Clone(n.Required), slices.Clone(n.Prefers)
	for i := range n.Required {
		n.Required[i] = each(n.Required[i])
	}
	for i, w := range n.Prefers {
		if w.Need != nil {
			x := each(*w.Need)
			n.Prefers[i].Need = &x
		}
	}
	return n
}

// Entries are all needs, also those among the wishes.
func (n Needs) Entries() []Need {
	out := slices.Clone(n.Required)
	for _, w := range n.Prefers {
		if w.Need != nil {
			out = append(out, *w.Need)
		}
	}
	return out
}

// Uses reports whether a type of need or one of these measurements is in it. To know about GPUs takes a
// question to every machine, so that is only asked when it is.
func (n Needs) Uses(typ string, measures ...string) bool {
	return slices.ContainsFunc(n.Entries(), func(x Need) bool { return x.Type == typ }) ||
		slices.ContainsFunc(n.Prefers, func(w Wish) bool { return w.Need == nil && slices.Contains(measures, w.Measure) })
}
