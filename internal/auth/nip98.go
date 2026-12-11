package auth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/nbd-wtf/go-nostr"
)

const (
	// NIP98Kind is the kind for NIP-98 HTTP Auth events
	NIP98Kind = 27235

	// DefaultMaxTimeDrift is the maximum allowed timestamp drift (60 seconds per NIP-98 spec)
	DefaultMaxTimeDrift = 60 * time.Second

	// DefaultUsedEventTimeout bounds recording a used event (as cloistr-relay).
	DefaultUsedEventTimeout = 5 * time.Second

	// PubkeyContextKey is the context key for the authenticated pubkey
	PubkeyContextKey = "auth_pubkey"
)

var (
	ErrMissingAuth     = errors.New("missing Authorization header")
	ErrInvalidFormat   = errors.New("invalid Authorization format, expected 'Nostr <base64>'")
	ErrInvalidBase64   = errors.New("invalid base64 encoding")
	ErrInvalidEvent    = errors.New("invalid event JSON")
	ErrWrongKind       = errors.New("invalid event kind, expected 27235")
	ErrInvalidID       = errors.New("event id does not match the event")
	ErrInvalidSig      = errors.New("invalid signature")
	ErrExpiredEvent    = errors.New("event timestamp too old or in future")
	ErrMissingURL      = errors.New("missing 'u' (URL) tag")
	ErrURLMismatch     = errors.New("URL mismatch")
	ErrMissingMethod   = errors.New("missing 'method' tag")
	ErrMethodMismatch  = errors.New("method mismatch")
	ErrReplayed        = errors.New("event already used")
	ErrReplayCheck     = errors.New("could not check the event is unused")
	ErrBodyTooLarge = errors.New("request body too large")
	ErrMissingPayload  = errors.New("signed request missing payload tag for body")
	ErrPayloadMismatch = errors.New("body does not match signed payload hash")
)

// UsedEvents records the NIP-98 events a service has accepted.
type UsedEvents interface {
	// MarkNIP98EventUsed records eventID until expires. It returns false when
	// the event was already recorded.
	MarkNIP98EventUsed(ctx context.Context, eventID string, expires time.Time) (bool, error)
}

// NIP98Config configures NIP-98 validation
type NIP98Config struct {
	MaxTimeDrift       time.Duration
	RequirePayloadHash bool
	// UsedEventTimeout bounds recording a used event; past it the request
	// is refused. Default DefaultUsedEventTimeout.
	UsedEventTimeout time.Duration
	// Origins are the scheme://host values a signed URL may name, such as
	// https://me.cloistr.xyz. A URL with any other origin is refused.
	Origins []string
}

// DefaultNIP98Config returns sensible defaults
func DefaultNIP98Config() NIP98Config {
	return NIP98Config{
		MaxTimeDrift:       DefaultMaxTimeDrift,
		RequirePayloadHash: false,
	}
}

// NIP98Validator validates NIP-98 HTTP Auth events
type NIP98Validator struct {
	config  NIP98Config
	origins map[string]bool // normalized Origins
}

// NewNIP98Validator creates a new validator
func NewNIP98Validator(config NIP98Config) *NIP98Validator {
	if config.MaxTimeDrift == 0 {
		config.MaxTimeDrift = DefaultMaxTimeDrift
	}
	if config.UsedEventTimeout == 0 {
		config.UsedEventTimeout = DefaultUsedEventTimeout
	}
	origins := make(map[string]bool, len(config.Origins))
	for _, o := range config.Origins {
		if o = normalizeOrigin(o); o != "" {
			origins[o] = true
		}
	}
	return &NIP98Validator{config: config, origins: origins}
}

// normalizeOrigin returns "scheme://host" in lower case, or "" for anything
// that is not exactly that.
func normalizeOrigin(o string) string {
	u, err := url.Parse(strings.TrimSuffix(strings.TrimSpace(o), "/"))
	if err != nil || u.Scheme == "" || u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return ""
	}
	return strings.ToLower(u.Scheme + "://" + u.Host)
}

// ValidateRequest validates a NIP-98 Authorization header
// Returns the authenticated pubkey on success
func (v *NIP98Validator) ValidateRequest(r *http.Request) (string, error) {
	event, err := v.validate(r)
	if err != nil {
		return "", err
	}
	return event.PubKey, nil
}

// validate runs every check on the request's NIP-98 event and returns it.
func (v *NIP98Validator) validate(r *http.Request) (*nostr.Event, error) {
	authHeader := r.Header.Get("Authorization")
	if authHeader == "" {
		return nil, ErrMissingAuth
	}

	if !strings.HasPrefix(authHeader, "Nostr ") {
		return nil, ErrInvalidFormat
	}

	// Decode base64 event
	base64Event := strings.TrimPrefix(authHeader, "Nostr ")
	eventJSON, err := base64.StdEncoding.DecodeString(base64Event)
	if err != nil {
		return nil, ErrInvalidBase64
	}

	// Parse event
	var event nostr.Event
	if err := json.Unmarshal(eventJSON, &event); err != nil {
		return nil, ErrInvalidEvent
	}

	// Validate event
	if err := v.validateEvent(&event, r); err != nil {
		return nil, err
	}
	if v.config.RequirePayloadHash {
		if err := checkPayload(&event, r); err != nil {
			return nil, err
		}
	}

	return &event, nil
}

// ValidateRequestOnce is ValidateRequest that accepts each event once: the
// event is recorded in used after every other check passes, and refused if
// it was recorded before or the record cannot be checked.
func (v *NIP98Validator) ValidateRequestOnce(r *http.Request, used UsedEvents) (string, error) {
	event, err := v.validate(r)
	if err != nil {
		return "", err
	}
	expires := event.CreatedAt.Time().Add(5 * v.config.MaxTimeDrift)
	ctx, cancel := context.WithTimeout(r.Context(), v.config.UsedEventTimeout)
	defer cancel()
	fresh, err := used.MarkNIP98EventUsed(ctx, event.ID, expires)
	if err != nil {
		slog.Error("NIP-98 used-event record failed", "error", err)
		return "", ErrReplayCheck
	}
	if !fresh {
		return "", ErrReplayed
	}
	return event.PubKey, nil
}

// validateEvent validates all NIP-98 requirements
func (v *NIP98Validator) validateEvent(event *nostr.Event, r *http.Request) error {
	// Check kind (must be 27235)
	if event.Kind != NIP98Kind {
		return ErrWrongKind
	}

	// The signature covers the event's content but not its id field, which
	// is the sender's to write: check it is the event's own, first.
	if !event.CheckID() {
		return ErrInvalidID
	}

	// Verify signature
	ok, err := event.CheckSignature()
	if err != nil || !ok {
		return ErrInvalidSig
	}

	// Check timestamp (must be within drift window)
	eventTime := event.CreatedAt.Time()
	drift := time.Since(eventTime)
	if drift < 0 {
		drift = -drift
	}
	if drift > v.config.MaxTimeDrift {
		return ErrExpiredEvent
	}

	// Validate URL tag
	urlTag := getTagValue(event.Tags, "u")
	if urlTag == "" {
		return ErrMissingURL
	}

	if !v.urlMatches(urlTag, r) {
		slog.Debug("URL mismatch", "got", urlTag, "path", r.URL.Path)
		return ErrURLMismatch
	}

	// Validate method tag
	methodTag := getTagValue(event.Tags, "method")
	if methodTag == "" {
		return ErrMissingMethod
	}
	if !strings.EqualFold(methodTag, r.Method) {
		return ErrMethodMismatch
	}

	return nil
}

// BodyBearing reports whether a request with method carries a body that
// must be signed.
func BodyBearing(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch:
		return true
	default:
		return false
	}
}

// MaxSignedBody is the largest POST, PUT or PATCH body read to check it
// against the payload tag: any key can sign, so the read must be bounded.
const MaxSignedBody = 1 << 20

// checkPayload requires a body sent with POST, PUT or PATCH to be the one
// signed in the payload tag (SHA-256, hex). It reads the body and puts it
// back for the handler.
func checkPayload(event *nostr.Event, r *http.Request) error {
	if !BodyBearing(r.Method) || r.Body == nil {
		return nil
	}
	body, err := io.ReadAll(http.MaxBytesReader(nil, r.Body, MaxSignedBody))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return ErrBodyTooLarge
		}
		return fmt.Errorf("read body: %w", err)
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	if len(body) == 0 {
		return nil
	}
	want := getTagValue(event.Tags, "payload")
	if want == "" {
		return ErrMissingPayload
	}
	sum := sha256.Sum256(body)
	if !strings.EqualFold(want, hex.EncodeToString(sum[:])) {
		return ErrPayloadMismatch
	}
	return nil
}

// getTagValue retrieves the first value for a tag
func getTagValue(tags nostr.Tags, name string) string {
	for _, tag := range tags {
		if len(tag) >= 2 && tag[0] == name {
			return tag[1]
		}
	}
	return ""
}

// urlMatches reports whether the signed URL names this request: its origin
// is one of the configured origins, and its path and query are the request's.
// The request's Host and X-Forwarded-* headers are not used: whoever sends
// the request writes those, so they cannot say which service an event was
// signed for.
func (v *NIP98Validator) urlMatches(signed string, r *http.Request) bool {
	u, err := url.Parse(signed)
	if err != nil || u.User != nil || u.Fragment != "" {
		return false
	}
	if !v.origins[normalizeOrigin(u.Scheme+"://"+u.Host)] {
		return false
	}
	// Trailing slash and case are forgiven, as before.
	want := strings.TrimSuffix(r.URL.EscapedPath(), "/")
	got := strings.TrimSuffix(u.EscapedPath(), "/")
	return strings.EqualFold(got, want) && u.RawQuery == r.URL.RawQuery
}

// NIP98Middleware creates Gin middleware for NIP-98 authentication
func NIP98Middleware(validator *NIP98Validator) gin.HandlerFunc {
	return func(c *gin.Context) {
		pubkey, err := validator.ValidateRequest(c.Request)
		if err != nil {
			slog.Debug("NIP-98 auth failed", "error", err, "path", c.Request.URL.Path)
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{
				"error":   "Authentication required",
				"details": err.Error(),
			})
			return
		}

		// Store pubkey in context for handlers
		c.Set(PubkeyContextKey, pubkey)
		c.Next()
	}
}

// GetPubkey retrieves the authenticated pubkey from Gin context
func GetPubkey(c *gin.Context) string {
	if pubkey, exists := c.Get(PubkeyContextKey); exists {
		if pk, ok := pubkey.(string); ok {
			return pk
		}
	}
	return ""
}
