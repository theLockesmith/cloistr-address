package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	_ "github.com/lib/pq"

	"git.aegis-hq.xyz/coldforge/cloistr-me/internal/auth"
	"git.aegis-hq.xyz/coldforge/cloistr-me/internal/config"
	"git.aegis-hq.xyz/coldforge/cloistr-me/internal/storage"
)

// Real-Postgres tests: what a transferred address keeps, and withdrawals.

func pgHandler(t *testing.T) (*Handler, *sql.DB) {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping DB-integration test")
	}
	db, err := sql.Open("postgres", url)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	if err := db.Ping(); err != nil {
		t.Fatalf("ping db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	gin.SetMode(gin.TestMode)
	return NewHandler(&config.Config{Domain: "cloistr.xyz"}, storage.NewWithDB(db)), db
}

func randHex(t *testing.T, n int) string {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

func mustExec(t *testing.T, db interface {
	Exec(string, ...any) (sql.Result, error)
}, q string, args ...any) {
	t.Helper()
	if _, err := db.Exec(q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

// as calls an authenticated handler as pubkey.
func as(pubkey string, handler gin.HandlerFunc, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/", bytes.NewBufferString(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(auth.PubkeyContextKey, pubkey)
	handler(c)
	return w
}

type ownedAddress struct {
	id       int64
	username string
	owner    string
}

// addressWithWallet registers an address whose owner has set a wallet and a relay.
func addressWithWallet(t *testing.T, h *Handler, db *sql.DB) ownedAddress {
	t.Helper()
	owner := randHex(t, 32)
	name := "tw" + randHex(t, 8)
	mustExec(t, db, `INSERT INTO users (pubkey) VALUES ($1)`, owner)
	addr, err := h.store.AtomicRegisterAddress(context.Background(), name, "cloistr.xyz", owner, false)
	if err != nil || addr == nil {
		t.Fatalf("register: %v, %v", addr, err)
	}
	if w := as(owner, h.updateLightningConfig, `{"mode":"proxy","proxy_address":"old@wallet.example"}`); w.Code != http.StatusOK {
		t.Fatalf("set wallet: %d %s", w.Code, w.Body)
	}
	mustExec(t, db, `INSERT INTO address_relays (address_id, relay_url) VALUES ($1, 'wss://old-owner.example')`, addr.ID)
	return ownedAddress{addr.ID, name, owner}
}

func lnurlp(h *Handler, path string) string {
	w := httptest.NewRecorder()
	h.Router().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/.well-known/lnurlp/"+path, nil))
	return w.Body.String()
}

func ownerOf(t *testing.T, db *sql.DB, id int64) string {
	t.Helper()
	var pk string
	if err := db.QueryRow(`SELECT pubkey FROM addresses WHERE id = $1`, id).Scan(&pk); err != nil {
		t.Fatal(err)
	}
	return pk
}

func TestTransfer_DropsThePreviousOwnersSettings(t *testing.T) {
	transfers := map[string]func(*testing.T, *Handler, ownedAddress, string){
		"by the owner": func(t *testing.T, h *Handler, a ownedAddress, to string) {
			if w := as(a.owner, h.transferAddress, `{"new_pubkey":"`+to+`"}`); w.Code != http.StatusOK {
				t.Fatalf("transfer: %d %s", w.Code, w.Body)
			}
		},
		"by an admin": func(t *testing.T, h *Handler, a ownedAddress, to string) {
			if err := h.store.AdminTransferAddress(context.Background(), randHex(t, 32), "", a.username, "cloistr.xyz", to); err != nil {
				t.Fatalf("admin transfer: %v", err)
			}
		},
	}
	for name, transfer := range transfers {
		t.Run(name, func(t *testing.T) {
			h, db := pgHandler(t)
			a := addressWithWallet(t, h, db)
			other := addressWithWallet(t, h, db)
			if got := lnurlp(h, a.username); !strings.Contains(got, "payRequest") {
				t.Fatalf("before the transfer: %s", got)
			}

			to := randHex(t, 32)
			transfer(t, h, a, to)

			if got := ownerOf(t, db, a.id); got != to {
				t.Fatalf("owner = %s, want the new owner", got)
			}
			for _, path := range []string{a.username, a.username + "/callback?amount=1000000"} {
				if got := lnurlp(h, path); !strings.Contains(got, "Lightning Address not configured") {
					t.Errorf("%s = %s, want no wallet set", path, got)
				}
			}
			if relays, err := h.store.GetAddressRelays(context.Background(), a.id); err != nil || len(relays) != 0 {
				t.Errorf("relays = %v, %v; want none", relays, err)
			}
			if got := lnurlp(h, other.username); !strings.Contains(got, "payRequest") {
				t.Errorf("another address lost its wallet: %s", got)
			}

			if w := as(to, h.updateLightningConfig, `{"mode":"proxy","proxy_address":"new@wallet.example"}`); w.Code != http.StatusOK {
				t.Fatalf("new owner sets a wallet: %d %s", w.Code, w.Body)
			}
			if got := lnurlp(h, a.username); !strings.Contains(got, "payRequest") {
				t.Errorf("after the new owner set a wallet: %s", got)
			}
		})
	}
}

// duringTransfer runs call while a transfer of a to newOwner has done its
// writes but not committed, so call still reads the old owner. It commits once
// call has either finished or is waiting on the transfer.
func duringTransfer(t *testing.T, db *sql.DB, a ownedAddress, newOwner string, call func() *httptest.ResponseRecorder) *httptest.ResponseRecorder {
	t.Helper()
	mustExec(t, db, `INSERT INTO users (pubkey) VALUES ($1)`, newOwner)
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	mustExec(t, tx, `UPDATE addresses SET pubkey = $2 WHERE id = $1`, a.id, newOwner)
	mustExec(t, tx, `DELETE FROM address_lightning WHERE address_id = $1`, a.id)
	var pid int
	if err := tx.QueryRow(`SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}

	result := make(chan *httptest.ResponseRecorder, 1)
	go func() { result <- call() }()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var waiting bool
		if err := db.QueryRow(`SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid)))`, pid).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting || len(result) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the call neither finished nor waited on the transfer")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return <-result
}

func TestTransfer_PreviousOwnerCannotPutTheirWalletBack(t *testing.T) {
	h, db := pgHandler(t)
	a := addressWithWallet(t, h, db)
	w := duringTransfer(t, db, a, randHex(t, 32), func() *httptest.ResponseRecorder {
		return as(a.owner, h.updateLightningConfig, `{"mode":"proxy","proxy_address":"old@wallet.example"}`)
	})
	if w.Code != http.StatusConflict {
		t.Errorf("status = %d %s, want 409", w.Code, w.Body)
	}
	if got := lnurlp(h, a.username); !strings.Contains(got, "Lightning Address not configured") {
		t.Errorf("lookup = %s, want no wallet set", got)
	}
}

func TestTransfer_PreviousOwnerCannotTransferAgain(t *testing.T) {
	h, db := pgHandler(t)
	a := addressWithWallet(t, h, db)
	buyer := randHex(t, 32)
	w := duringTransfer(t, db, a, buyer, func() *httptest.ResponseRecorder {
		return as(a.owner, h.transferAddress, `{"new_pubkey":"`+randHex(t, 32)+`"}`)
	})
	if w.Code != http.StatusConflict {
		t.Errorf("status = %d %s, want 409", w.Code, w.Body)
	}
	if got := ownerOf(t, db, a.id); got != buyer {
		t.Errorf("the address left its new owner")
	}
}

func TestWithdraw_IsRefusedAndTakesNothing(t *testing.T) {
	h, db := pgHandler(t)
	pk := randHex(t, 32)
	if err := h.store.AddCredits(context.Background(), pk, 1000, "test", "test"); err != nil {
		t.Fatal(err)
	}
	w := as(pk, h.withdrawCredits, `{"amount_sats":500,"lightning_address":"me@wallet.example"}`)
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "not available") {
		t.Errorf("response = %d %s, want 503 saying withdrawals are not available", w.Code, w.Body)
	}
	if got, err := h.store.GetCredits(context.Background(), pk); err != nil || got != 1000 {
		t.Errorf("balance = %d, %v; want 1000", got, err)
	}
	var rows int
	if err := db.QueryRow(`SELECT (SELECT COUNT(*) FROM credit_withdrawals WHERE pubkey = $1)
		+ (SELECT COUNT(*) FROM credit_history WHERE pubkey = $1 AND amount_sats < 0)`, pk).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Errorf("%d withdrawal or deduction rows, want 0", rows)
	}
}
