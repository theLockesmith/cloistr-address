package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"regexp"
	"testing"

	"github.com/nbd-wtf/go-nostr"

	"git.aegis-hq.xyz/coldforge/cloistr-common/crypto"
)

// Two identical requests in the same second must be two different events,
// or a server that accepts each event once refuses the second.
func TestSignNIP98_EveryHeaderIsADifferentEvent(t *testing.T) {
	signer, err := crypto.NewLocalSigner(nostr.GeneratePrivateKey())
	if err != nil {
		t.Fatal(err)
	}
	nonce := func() (string, string) {
		h, err := signNIP98(context.Background(), signer, "POST", "https://me.example/admin/v1/quotas", []byte(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := base64.StdEncoding.DecodeString(h[len("Nostr "):])
		var ev nostr.Event
		if err := json.Unmarshal(raw, &ev); err != nil {
			t.Fatal(err)
		}
		if tag := ev.Tags.Find("nonce"); tag != nil {
			return tag[1], ev.ID
		}
		return "", ev.ID
	}
	a, idA := nonce()
	b, idB := nonce()
	if !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(a) {
		t.Fatalf("nonce = %q, want 32 hex digits", a)
	}
	if a == b || idA == idB {
		t.Fatalf("two headers share nonce %q / id %q", a, idA)
	}
}
