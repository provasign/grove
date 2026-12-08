package core

import (
	"reflect"
	"testing"
)

func TestCapabilityArgKeyRoundTrip(t *testing.T) {
	for _, args := range [][]string{
		{"AES/GCM/NoPadding"},
		{"", "2048"},
		{"a,b@c=d&e%f", "", "x y"},
		{"Ünïcode", "true"},
	} {
		s := CapabilityArgKey("jvm:javax.crypto#Cipher.getInstance", args)
		for _, c := range []string{",", "@"} {
			if containsByte(s, c[0]) {
				t.Fatalf("%q: encoded %q holds %q, which the marker list uses", args, s, c)
			}
		}
		key, got, ok := ParseCapabilityArgKey(s)
		if !ok || key != "jvm:javax.crypto#Cipher.getInstance" || !reflect.DeepEqual(got, args) {
			t.Fatalf("%q: round trip gave %q %q %v", args, key, got, ok)
		}
	}
	if s := CapabilityArgKey("go:crypto/aes#NewCipher", []string{"", ""}); s != "" {
		t.Fatalf("no constant argument: want no record, got %q", s)
	}
}

func containsByte(s string, b byte) bool {
	for i := 0; i < len(s); i++ {
		if s[i] == b {
			return true
		}
	}
	return false
}
