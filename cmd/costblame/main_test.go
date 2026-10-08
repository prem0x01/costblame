package main

import (
	"testing"
)

func TestResolveAPIToken(t *testing.T) {
	if tok, generated, err := resolveAPIToken("fixed"); err != nil || generated || tok != "fixed" {
		t.Errorf("configured token: %q %v %v", tok, generated, err)
	}
	a, gen, err := resolveAPIToken("")
	b, _, _ := resolveAPIToken("")
	if err != nil || !gen || len(a) < 20 || a == b {
		t.Errorf("a generated token must be long, random and flagged: %q %q gen=%v err=%v", a, b, gen, err)
	}
}
