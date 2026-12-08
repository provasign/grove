package core

import "testing"

func TestCapabilityKey(t *testing.T) {
	for key, want := range map[string]bool{
		"go:crypto/md5#Sum":                   true,
		"go:crypto#SHA256.New":                true,
		"go:os/exec#Command":                  true,
		"go:os#StartProcess":                  true,
		"go:os#Open":                          false,
		"go:net/http#Get":                     true,
		"go:fmt#Println":                      false,
		"go:database/sql#Open":                true,
		"jvm:javax.crypto#Cipher.getInstance": true,
		"jvm:java.security.spec#RSAKeyGenParameterSpec.RSAKeyGenParameterSpec": true,
		"jvm:java.util#Random.nextInt":                                         true,
		"jvm:java.util#RandomAccess":                                           false,
		"jvm:java.lang#Runtime.exec":                                           true,
		"jvm:java.lang#String.valueOf":                                         false,
		"npm:node:child_process#exec":                                          true,
		"npm:node:fs#readFile":                                                 false,
		"py:hashlib#md5":                                                       true,
		"py:os#system":                                                         true,
		"py:os#execvp":                                                         true,
		"py:os#path.join":                                                      false,
		"py:urllib.request#urlopen":                                            true,
		"py:json#loads":                                                        false,
	} {
		if got := CapabilityKey(key); got != want {
			t.Errorf("CapabilityKey(%s) = %v, want %v", key, got, want)
		}
	}
}
