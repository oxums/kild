package rotation

import (
	"crypto/rand"
	"math/big"
)

// Password draws n characters from alphabet with crypto/rand, uniformly
// (rand.Int rejects out-of-range draws, so there is no modulo bias).
// CheckAlphabet keeps the alphabet URL-safe: the value fits in a
// DATABASE_URL and in SQL with no escaping.
func Password(n int, alphabet string) (string, error) {
	set := []rune(alphabet)
	max := big.NewInt(int64(len(set)))
	out := make([]rune, n)
	for i := range out {
		k, err := rand.Int(rand.Reader, max)
		if err != nil {
			return "", err
		}
		out[i] = set[k.Int64()]
	}
	return string(out), nil
}
