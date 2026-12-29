package auth

import (
	"bytes"
	"compress/gzip"
	_ "embed"
	"io"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

// The 10,000 most used passwords of at least 8 characters, lower case, one in a line. They are the first
// ones in SecLists' xato-net-10-million-passwords-100000.txt (MIT License, Copyright (c) 2018 Daniel
// Miessler), which Mark Burnett made and gave to the public domain in 2015. NIST wants a list that covers
// what somebody tries before the sign-in locks, and says that a much longer one adds little.
//
//go:embed common.txt.gz
var commonGz []byte

var common = sync.OnceValue(func() map[string]bool {
	out := map[string]bool{}
	z, err := gzip.NewReader(bytes.NewReader(commonGz))
	if err != nil {
		return out
	}
	b, _ := io.ReadAll(z)
	for w := range strings.Lines(string(b)) {
		out[strings.TrimSuffix(w, "\n")] = true
	}
	return out
})

// guessed says why pw is one of the first that somebody would try, or "": it is on the list, or it is made
// of nothing but about (the person's name and address) or "kild", with a date or a few signs.
func guessed(pw string, about []string) string {
	pw = strings.ToLower(pw)
	if common()[pw] {
		return "it is one of the most used passwords, and those are tried first"
	}
	left := letters(pw)
	if left == "" || utf8.RuneCountInString(pw)-utf8.RuneCountInString(left) > 8 {
		return ""
	}
	var words []string
	for _, a := range append([]string{"kild"}, about...) {
		a = strings.ToLower(a)
		local, _, _ := strings.Cut(a, "@")
		words = append(words, letters(a), letters(local))
		words = append(words, strings.FieldsFunc(local, func(r rune) bool { return !unicode.IsLetter(r) })...)
	}
	slices.SortFunc(words, func(a, b string) int { return len(b) - len(a) }) // annsmith before ann
	for _, w := range words {
		if utf8.RuneCountInString(w) >= 3 {
			left = strings.ReplaceAll(left, w, "")
		}
	}
	if left == "" {
		return "it is made of your name, your address or the word kild, and those are tried first"
	}
	return ""
}

func letters(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) {
			return r
		}
		return -1
	}, s)
}
