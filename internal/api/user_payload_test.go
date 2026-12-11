package api

import (
	"encoding/base64"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/nbd-wtf/go-nostr"

	"git.aegis-hq.xyz/coldforge/cloistr-me/internal/config"
)

// The signed-in user routes refuse a body that was not signed, before any
// handler runs; as the admin routes do.
func TestUserRoutes_RefuseAnUnsignedBody(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := NewHandler(&config.Config{Domain: "cloistr.xyz"}, nil).Router()
	for _, c := range []struct{ method, path, body string }{
		{"PUT", "/api/v1/addresses/lightning", `{"mode":"proxy","proxy_address":"a@b.c"}`},
		{"POST", "/api/v1/addresses/transfer", `{"new_pubkey":"` + strings.Repeat("a", 64) + `"}`},
		{"POST", "/api/v1/purchase/invoice", `{"username":"alice"}`},
	} {
		ev := nostr.Event{Kind: 27235, CreatedAt: nostr.Now(), Tags: nostr.Tags{
			{"u", "https://me.cloistr.xyz" + c.path}, {"method", c.method},
		}}
		if err := ev.Sign(nostr.GeneratePrivateKey()); err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(ev)
		req := httptest.NewRequest(c.method, c.path, strings.NewReader(c.body))
		req.Header.Set("Authorization", "Nostr "+base64.StdEncoding.EncodeToString(raw))
		w := httptest.NewRecorder()
		func() {
			// A handler reached with a nil store panics: that is a failure too.
			defer func() {
				if p := recover(); p != nil {
					t.Errorf("%s %s reached the handler (%v)", c.method, c.path, p)
				}
			}()
			r.ServeHTTP(w, req)
		}()
		if w.Code != 401 || !strings.Contains(w.Body.String(), "payload") {
			t.Errorf("%s %s = %d %s, want 401 about the payload", c.method, c.path, w.Code, w.Body.String())
		}
	}
}
