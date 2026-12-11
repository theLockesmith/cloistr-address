package api

import (
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/nbd-wtf/go-nostr"

	"git.aegis-hq.xyz/coldforge/cloistr-me/internal/config"
	"git.aegis-hq.xyz/coldforge/cloistr-me/internal/storage"
)

func onceHandler(t *testing.T) *Handler {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping DB-integration test")
	}
	db, err := sql.Open("postgres", url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	gin.SetMode(gin.TestMode)
	return NewHandler(&config.Config{Domain: "cloistr.xyz"}, storage.NewWithDB(db))
}

func signedGet(t *testing.T, path string) string {
	t.Helper()
	ev := nostr.Event{Kind: 27235, CreatedAt: nostr.Now(), Tags: nostr.Tags{
		{"u", "https://me.cloistr.xyz" + path}, {"method", "GET"},
	}}
	if err := ev.Sign(nostr.GeneratePrivateKey()); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(ev)
	return "Nostr " + base64.StdEncoding.EncodeToString(raw)
}

// A signed-in route accepts a header once; the optional check on the
// availability route does not record it, so reusing a header there still
// identifies the caller instead of turning them anonymous.
func TestNIP98_SignedInRoutesAcceptAHeaderOnce(t *testing.T) {
	r := onceHandler(t).Router()
	get := func(path, header string) int {
		req := httptest.NewRequest("GET", path, nil)
		req.Header.Set("Authorization", header)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code
	}

	header := signedGet(t, "/api/v1/credits")
	if code := get("/api/v1/credits", header); code != 200 {
		t.Fatalf("first use = %d, want 200", code)
	}
	if code := get("/api/v1/credits", header); code != 401 {
		t.Fatalf("second use = %d, want 401", code)
	}

	check := signedGet(t, "/api/v1/addresses/check/someone")
	for i := 0; i < 2; i++ {
		if code := get("/api/v1/addresses/check/someone", check); code != 200 {
			t.Fatalf("availability check %d = %d, want 200", i+1, code)
		}
	}
}
