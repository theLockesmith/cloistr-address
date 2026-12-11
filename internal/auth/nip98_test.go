package auth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/nbd-wtf/go-nostr"
)

const (
	testOrigin = "https://me.example"
	testPath   = "/api/v1/addresses/me"
	testURL    = testOrigin + testPath
)

// inside is where requests arrive: the service's own address, behind the
// proxy that terminated TLS.
const inside = "http://cloistr-me:8080"

func testValidator() *NIP98Validator {
	cfg := DefaultNIP98Config()
	cfg.Origins = []string{testOrigin, "https://example"}
	return NewNIP98Validator(cfg)
}

// signedHeader is a valid NIP-98 header for GET testURL, after edit changes
// the signed event.
func signedHeader(t *testing.T, edit func(*nostr.Event)) string {
	t.Helper()
	return signedHeaderFor(t, testURL, edit)
}

func signedHeaderFor(t *testing.T, u string, edit func(*nostr.Event)) string {
	t.Helper()
	ev := nostr.Event{
		Kind: NIP98Kind, CreatedAt: nostr.Now(),
		Tags: nostr.Tags{{"u", u}, {"method", "GET"}},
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
	return validateAt(inside+testPath, header, nil)
}

func validateAt(target, header string, extra map[string]string) error {
	r := httptest.NewRequest("GET", target, nil)
	r.Header.Set("Authorization", header)
	for k, v := range extra {
		r.Header.Set(k, v)
	}
	_, err := testValidator().ValidateRequest(r)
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

// The signed URL names one of the service's own origins, whatever Host or
// forwarding headers the request arrived with.
func TestValidateRequest_AcceptsAConfiguredOrigin(t *testing.T) {
	for name, c := range map[string]struct {
		signed string
		extra  map[string]string
	}{
		"me host":                  {testURL, nil},
		"apex host":                {"https://example" + testPath, nil},
		"host in upper case":       {"https://ME.example" + testPath, nil},
		"forwarded host elsewhere": {testURL, map[string]string{"X-Forwarded-Host": "other.example", "X-Forwarded-Proto": "http"}},
	} {
		t.Run(name, func(t *testing.T) {
			if err := validateAt(inside+testPath, signedHeaderFor(t, c.signed, nil), c.extra); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// An event signed for another service is not accepted here, even when the
// request claims, through forwarding headers, to be for that service.
func TestValidateRequest_RefusesAnotherOrigin(t *testing.T) {
	forwardedAs := func(host string) map[string]string {
		return map[string]string{"X-Forwarded-Host": host, "X-Forwarded-Proto": "https"}
	}
	for name, c := range map[string]struct {
		signed string
		extra  map[string]string
	}{
		"another service":        {"https://other.example" + testPath, forwardedAs("other.example")},
		"a longer host":          {"https://me.example.evil" + testPath, forwardedAs("me.example.evil")},
		"plain http":             {"http://me.example" + testPath, map[string]string{"X-Forwarded-Proto": "http", "X-Forwarded-Host": "me.example"}},
		"another port":           {"https://me.example:8443" + testPath, forwardedAs("me.example:8443")},
		"credentials in the URL": {"https://me.example@other.example" + testPath, forwardedAs("me.example@other.example")},
		"no scheme":              {"me.example" + testPath, forwardedAs("me.example")},
	} {
		t.Run(name, func(t *testing.T) {
			err := validateAt(inside+testPath, signedHeaderFor(t, c.signed, nil), c.extra)
			if !errors.Is(err, ErrURLMismatch) {
				t.Fatalf("err = %v, want ErrURLMismatch", err)
			}
		})
	}
}

func TestValidateRequest_PathAndQueryMustMatch(t *testing.T) {
	for name, c := range map[string]struct{ signed, target string }{
		"another path":  {testOrigin + "/api/v1/credits", inside + testPath},
		"another query": {testURL + "?a=1", inside + testPath + "?a=2"},
		"query dropped": {testURL, inside + testPath + "?a=1"},
	} {
		t.Run(name, func(t *testing.T) {
			if err := validateAt(c.target, signedHeaderFor(t, c.signed, nil), nil); !errors.Is(err, ErrURLMismatch) {
				t.Fatalf("err = %v, want ErrURLMismatch", err)
			}
		})
	}
	if err := validateAt(inside+testPath+"?a=1", signedHeaderFor(t, testURL+"?a=1", nil), nil); err != nil {
		t.Fatalf("same query: %v", err)
	}
}

func TestValidateRequest_NoOriginsRefusesEverything(t *testing.T) {
	r := httptest.NewRequest("GET", testURL, nil)
	r.Header.Set("Authorization", signedHeader(t, nil))
	if _, err := NewNIP98Validator(DefaultNIP98Config()).ValidateRequest(r); !errors.Is(err, ErrURLMismatch) {
		t.Fatalf("err = %v, want ErrURLMismatch", err)
	}
}

// bodyRequest is a request to testURL with body, signed with tags added.
func bodyRequest(t *testing.T, method, body string, tags ...nostr.Tag) *http.Request {
	t.Helper()
	ev := nostr.Event{
		Kind: NIP98Kind, CreatedAt: nostr.Now(),
		Tags: append(nostr.Tags{{"u", testURL}, {"method", method}}, tags...),
	}
	if err := ev.Sign(nostr.GeneratePrivateKey()); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(ev)
	r := httptest.NewRequest(method, inside+testPath, strings.NewReader(body))
	r.Header.Set("Authorization", "Nostr "+base64.StdEncoding.EncodeToString(b))
	return r
}

func payloadOf(body string) nostr.Tag {
	sum := sha256.Sum256([]byte(body))
	return nostr.Tag{"payload", hex.EncodeToString(sum[:])}
}

func requiringPayload() *NIP98Validator {
	cfg := DefaultNIP98Config()
	cfg.Origins = []string{testOrigin}
	cfg.RequirePayloadHash = true
	return NewNIP98Validator(cfg)
}

// A body sent with POST, PUT or PATCH must be the body that was signed.
func TestValidateRequest_BodyMustBeSigned(t *testing.T) {
	const body = `{"new_pubkey":"ab"}`
	for _, method := range []string{"POST", "PUT", "PATCH"} {
		t.Run(method, func(t *testing.T) {
			for name, c := range map[string]struct {
				tags []nostr.Tag
				want error
			}{
				"no payload tag":    {nil, ErrMissingPayload},
				"another body's":    {[]nostr.Tag{payloadOf(`{"new_pubkey":"cd"}`)}, ErrPayloadMismatch},
				"an empty payload":  {[]nostr.Tag{{"payload", ""}}, ErrMissingPayload},
				"the body's own":    {[]nostr.Tag{payloadOf(body)}, nil},
				"in upper case hex": {[]nostr.Tag{{"payload", strings.ToUpper(payloadOf(body)[1])}}, nil},
			} {
				r := bodyRequest(t, method, body, c.tags...)
				if _, err := requiringPayload().ValidateRequest(r); !errors.Is(err, c.want) {
					t.Errorf("%s: err = %v, want %v", name, err, c.want)
					continue
				}
				// The handler still reads the whole body.
				if got, _ := io.ReadAll(r.Body); c.want == nil && string(got) != body {
					t.Errorf("%s: handler reads %q, want %q", name, got, body)
				}
			}
		})
	}
}

// No body, or a method that carries none, needs no payload tag.
func TestValidateRequest_NoBodyNeedsNoPayload(t *testing.T) {
	for name, r := range map[string]*http.Request{
		"GET":           bodyRequest(t, "GET", ""),
		"DELETE":        bodyRequest(t, "DELETE", ""),
		"POST, no body": bodyRequest(t, "POST", ""),
	} {
		if _, err := requiringPayload().ValidateRequest(r); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The body is read to check it, and any key can sign a request: the read
// stops at MaxSignedBody.
func TestValidateRequest_BodyIsReadUpToALimit(t *testing.T) {
	atLimit := strings.Repeat("a", MaxSignedBody)
	if _, err := requiringPayload().ValidateRequest(bodyRequest(t, "POST", atLimit, payloadOf(atLimit))); err != nil {
		t.Fatalf("1 MiB body: %v", err)
	}
	over := atLimit + "a"
	if _, err := requiringPayload().ValidateRequest(bodyRequest(t, "POST", over, payloadOf(over))); !errors.Is(err, ErrBodyTooLarge) {
		t.Fatalf("1 MiB + 1 body: err = %v, want ErrBodyTooLarge", err)
	}
}

type usedEvents struct {
	ids     map[string]time.Time
	err     error
	callers int
}

func (u *usedEvents) MarkNIP98EventUsed(_ context.Context, id string, expires time.Time) (bool, error) {
	u.callers++
	if u.err != nil {
		return false, u.err
	}
	if _, ok := u.ids[id]; ok {
		return false, nil
	}
	u.ids[id] = expires
	return true, nil
}

func validateOnce(target, header string, used UsedEvents) error {
	r := httptest.NewRequest("GET", target, nil)
	r.Header.Set("Authorization", header)
	_, err := testValidator().ValidateRequestOnce(r, used)
	return err
}

func TestValidateRequestOnce_AcceptsAnEventOnce(t *testing.T) {
	used := &usedEvents{ids: map[string]time.Time{}}
	var createdAt nostr.Timestamp
	header := signedHeader(t, func(ev *nostr.Event) { createdAt = ev.CreatedAt })
	if err := validateOnce(inside+testPath, header, used); err != nil {
		t.Fatalf("first use: %v", err)
	}
	if err := validateOnce(inside+testPath, header, used); !errors.Is(err, ErrReplayed) {
		t.Fatalf("second use: err = %v, want ErrReplayed", err)
	}
	for _, expires := range used.ids {
		if want := createdAt.Time().Add(5 * DefaultMaxTimeDrift); !expires.Equal(want) {
			t.Errorf("kept until %s, want %s (created_at + 5x the window)", expires, want)
		}
	}
	// Another header for the same request is another event.
	if err := validateOnce(inside+testPath, signedHeader(t, nil), used); err != nil {
		t.Fatalf("a second header: %v", err)
	}
}

// Only an event that passed every other check is recorded, so a header sent
// to the wrong URL first can still be used where it was meant for.
func TestValidateRequestOnce_RecordsOnlyAValidEvent(t *testing.T) {
	used := &usedEvents{ids: map[string]time.Time{}}
	header := signedHeader(t, nil)
	if err := validateOnce(inside+"/api/v1/credits", header, used); !errors.Is(err, ErrURLMismatch) {
		t.Fatalf("wrong URL: err = %v", err)
	}
	if used.callers != 0 {
		t.Fatalf("recorded an event that failed validation")
	}
	if err := validateOnce(inside+testPath, header, used); err != nil {
		t.Fatalf("right URL: %v", err)
	}
}

// If the record cannot be checked, the request is refused.
func TestValidateRequestOnce_RefusesWhenTheRecordFails(t *testing.T) {
	used := &usedEvents{ids: map[string]time.Time{}, err: errors.New("database down")}
	if err := validateOnce(inside+testPath, signedHeader(t, nil), used); !errors.Is(err, ErrReplayCheck) {
		t.Fatalf("err = %v, want ErrReplayCheck", err)
	}
}

type stuckEvents struct{}

func (stuckEvents) MarkNIP98EventUsed(ctx context.Context, _ string, _ time.Time) (bool, error) {
	<-ctx.Done()
	return false, ctx.Err()
}

// A record that does not answer refuses the request once the timeout passes.
func TestValidateRequestOnce_RecordIsBoundedInTime(t *testing.T) {
	cfg := DefaultNIP98Config()
	cfg.Origins = []string{testOrigin}
	cfg.UsedEventTimeout = 50 * time.Millisecond
	r := httptest.NewRequest("GET", inside+testPath, nil)
	r.Header.Set("Authorization", signedHeader(t, nil))
	// The call runs in its own goroutine with a 2 s deadline of the test's
	// own, so a missing timeout fails here quickly instead of hanging go test.
	done := make(chan error, 1)
	go func() {
		_, err := NewNIP98Validator(cfg).ValidateRequestOnce(r, stuckEvents{})
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, ErrReplayCheck) {
			t.Fatalf("err = %v, want ErrReplayCheck", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the record check did not give up within 2s: no timeout applied")
	}
	if got := NewNIP98Validator(DefaultNIP98Config()).config.UsedEventTimeout; got != 5*time.Second {
		t.Errorf("default timeout = %s, want 5s", got)
	}
}
