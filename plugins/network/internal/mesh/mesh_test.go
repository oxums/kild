package mesh

import (
	"encoding/base64"
	"testing"
)

func TestClamped(t *testing.T) {
	for range 20 {
		k, err := NewKey()
		if err != nil {
			t.Fatal(err)
		}
		c := Clamped(k)
		b, _ := base64.StdEncoding.DecodeString(c)
		if b[0]&7 != 0 || b[31]&192 != 64 { // curve25519_clamp_secret
			t.Fatalf("%s is not what the kernel keeps", c)
		}
		if PublicKey(c) != PublicKey(k) || Clamped(c) != c {
			t.Fatalf("%s became another key", k)
		}
	}
	if Clamped("no key") != "no key" {
		t.Error("what is no key has to reach wg, which says so")
	}
}
