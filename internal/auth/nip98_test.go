package auth

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/nbd-wtf/go-nostr"
)

const testURL = "http://me.example/api/v1/addresses/me"

// signedHeader is a valid NIP-98 header for GET testURL, after edit changes
// the signed event.
func signedHeader(t *testing.T, edit func(*nostr.Event)) string {
	t.Helper()
	ev := nostr.Event{
		Kind: NIP98Kind, CreatedAt: nostr.Now(),
		Tags: nostr.Tags{{"u", testURL}, {"method", "GET"}},
	}
	if err := ev.Sign(nostr.GeneratePrivateKey()); err != nil {
		t.Fatal(err)
	}
	if edit != nil {
		edit(&ev)
	}
	b, err := json.Marshal(ev)
	if err != nil {
		t.Fatal(err)
	}
	return "Nostr " + base64.StdEncoding.EncodeToString(b)
}

func validate(header string) error {
	r := httptest.NewRequest("GET", testURL, nil)
	r.Header.Set("Authorization", header)
	_, err := NewNIP98Validator(DefaultNIP98Config()).ValidateRequest(r)
	return err
}

func TestValidateRequest_AcceptsASignedEvent(t *testing.T) {
	if err := validate(signedHeader(t, nil)); err != nil {
		t.Fatal(err)
	}
}

// The signature covers the event's content, not its id field, so the id has
// to be checked on its own: anything keyed on it is otherwise up to the sender.
func TestValidateRequest_RefusesAnIDThatIsNotTheEvents(t *testing.T) {
	for name, id := range map[string]func(string) string{
		"another event's id": func(string) string { return strings.Repeat("ab", 32) },
		"no id":              func(string) string { return "" },
		"upper case":         strings.ToUpper,
		"one digit changed": func(id string) string {
			if id[0] == '0' {
				return "1" + id[1:]
			}
			return "0" + id[1:]
		},
	} {
		t.Run(name, func(t *testing.T) {
			err := validate(signedHeader(t, func(ev *nostr.Event) { ev.ID = id(ev.ID) }))
			if !errors.Is(err, ErrInvalidID) {
				t.Fatalf("err = %v, want ErrInvalidID", err)
			}
		})
	}
}
