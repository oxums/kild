package nodematch

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// bare is the field a word without "=" goes to, for each type.
func bare(typ, word string) (field, value string) {
	switch w := strings.ToLower(word); {
	case typ == TypeRAM && w == "swap", typ == TypeRAM && w == "includeswap":
		return "includeSwap", "true"
	case (typ == TypeRAM || typ == TypeCPU) && (w == "total" || w == "free"):
		return "of", w
	case typ == TypeRAM:
		return "amount", word
	case typ == TypeCPU && word[0] >= '0' && word[0] <= '9':
		return "cores", word
	case typ == TypeCPU:
		return "arch", word
	case typ == TypeGPU && (w == "available" || w == "any"):
		return "status", w
	case typ == TypeGPU && word[0] >= '0' && word[0] <= '9':
		return "count", word
	case typ == TypeGPU:
		return "model", word
	case typ == TypeDisk && (w == "ssd" || w == "hdd"):
		return "kind", w
	case typ == TypeDisk:
		return "free", word
	case typ == TypeLoad:
		return "below", word
	case typ == TypeNear:
		return "service", word
	case typ == TypeStep:
		return "same", word
	}
	return "is", word
}

// ParseNeed reads a need as somebody writes it in a command: the type, then its values. A value that is
// not clear by itself has its field before it, and one with spaces goes on to the next field:
//
//	ram 5gb+ swap      cpu 4+ arm64       gpu available model=RTX 4090 memory=16gb+
//	disk 50gb+ ssd     load 70%           label ssd,nvme         node not berlin-1
//	near db            step not download
//
// What is not possible is for Check to say.
func ParseNeed(s string) (Need, error) {
	var n Need
	if strings.HasPrefix(strings.TrimSpace(s), "{") {
		if err := json.Unmarshal([]byte(s), &n); err != nil {
			return n, fmt.Errorf("%s is no need in JSON: %w", s, err)
		}
		return n, nil
	}
	words := strings.Fields(s)
	if len(words) == 0 {
		return n, fmt.Errorf("a need is empty. Write one like: ram 5gb+")
	}
	n.Type = strings.ToLower(words[0])
	f, ok := fields[n.Type]
	if !ok {
		return n, fmt.Errorf("there is no need of the type %q. There are: %s. For example: ram 5gb+", words[0], strings.Join(Types, ", "))
	}
	values := map[string]string{}
	open := "" // the field whose value may go on
	for _, w := range words[1:] {
		field, value, is := strings.Cut(w, "=")
		switch {
		case is:
			i := slices.IndexFunc(f.all, func(x string) bool { return strings.EqualFold(x, field) })
			if i < 0 {
				return n, fmt.Errorf("%s has no %q. It has: %s", n.Type, field, strings.Join(f.all, ", "))
			}
			open = f.all[i]
			values[open] = value
		case strings.EqualFold(w, "not") && slices.Contains(f.all, "not"):
			open = "not"
		case open != "":
			values[open] = strings.TrimSpace(values[open] + " " + w)
		default:
			field, value = bare(n.Type, w)
			if values[field] != "" {
				value = values[field] + " " + value
			}
			values[field] = value
			if field == "model" {
				open = field
			}
		}
	}
	list := func(s string) Names {
		var out Names
		for _, x := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' && n.Type != TypeStep }) { // only steps have spaces in their names
			if x = strings.TrimSpace(x); x != "" {
				out = append(out, x)
			}
		}
		return out
	}
	n.Amount, n.Cores, n.Memory, n.Count, n.Free = Amount(values["amount"]), Amount(values["cores"]), Amount(values["memory"]), Amount(values["count"]), Amount(values["free"])
	n.IncludeSwap = values["includeSwap"] == "true"
	n.Of, n.Arch, n.Status, n.Model, n.Kind, n.Volume = values["of"], values["arch"], values["status"], values["model"], values["kind"], values["volume"]
	n.Below, n.Is, n.Not, n.Service, n.Same = values["below"], list(values["is"]), list(values["not"]), values["service"], values["same"]
	return n, nil
}

// ParseWish reads a wish: a measurement, or a need.
func ParseWish(s string) (Wish, error) {
	s = strings.TrimSpace(s)
	for _, m := range Measurements {
		if strings.EqualFold(m, s) {
			return Wish{Measure: m}, nil
		}
	}
	n, err := ParseNeed(s)
	if err != nil && !strings.Contains(s, " ") && !strings.HasPrefix(s, "{") {
		return Wish{}, fmt.Errorf("there is no measurement %q. There are: %s. A wish is written like a need: label nvme", s, strings.Join(Measurements, ", "))
	}
	return Wish{Need: &n}, err
}
