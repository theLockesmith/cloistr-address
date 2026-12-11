package api

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"git.aegis-hq.xyz/coldforge/cloistr-me/internal/auth"
	"git.aegis-hq.xyz/coldforge/cloistr-me/internal/btcpay"
	"git.aegis-hq.xyz/coldforge/cloistr-me/internal/config"
)

// Real-Postgres tests of what an invoice does when it settles, expires, is
// invalid or cannot be created, with a fake BTCPay. Whatever the order and
// however often BTCPay delivers, the buyer ends with the name or their sats.

const (
	nameCost   = 1000 // a second free-tier name
	partCredit = 200
	paidSats   = nameCost - partCredit
)

type fakeInvoice struct {
	amount                   json.Number
	status, additionalStatus string
	paidBTC                  string // total paid so far, as BTCPay reports it
	metadata                 map[string]any
}

type invoiceServer struct {
	mu       sync.Mutex
	invoices map[string]*fakeInvoice
	last     string
	onCreate func() // runs once the invoice exists, before the answer
	fail     bool   // answer the create with a 500, the invoice existing anyway
}

func (f *invoiceServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Method == http.MethodPost {
		var req struct {
			Amount   json.Number    `json:"amount"`
			Metadata map[string]any `json:"metadata"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.invoices[f.last] = &fakeInvoice{amount: req.Amount, status: "New", metadata: req.Metadata}
		if f.onCreate != nil {
			f.onCreate()
		}
		if f.fail {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": f.last, "amount": req.Amount.String()})
		return
	}
	if strings.HasSuffix(r.URL.Path, "/payment-methods") {
		id := strings.TrimSuffix(r.URL.Path, "/payment-methods")
		inv := f.invoices[id[strings.LastIndex(id, "/")+1:]]
		if inv == nil || inv.paidBTC == "" {
			_, _ = w.Write([]byte("[]"))
			return
		}
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{"paymentMethod": "BTC-CHAIN", "totalPaid": inv.paidBTC, "rate": "100000000.0"},
			{"paymentMethod": "BTC-LightningNetwork", "totalPaid": inv.paidBTC, "rate": "100000000.0"},
		})
		return
	}
	inv := f.invoices[r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]]
	if inv == nil {
		http.NotFound(w, r)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"amount": inv.amount.String(), "status": inv.status, "additionalStatus": inv.additionalStatus,
	})
}

type shop struct {
	*testing.T
	h     *Handler
	db    *sql.DB
	pay   *invoiceServer
	buyer string
	name  string
}

// newShop has a buyer who holds one name, has partCredit sats of credit, and
// wants a second name.
func newShop(t *testing.T) *shop {
	t.Helper()
	h, db := pgHandler(t)
	pay := &invoiceServer{invoices: map[string]*fakeInvoice{}, last: "inv-" + randHex(t, 8)}
	srv := httptest.NewServer(pay)
	t.Cleanup(srv.Close)
	h.btcpay = btcpay.NewClient(config.BTCPayConfig{URL: srv.URL, APIKey: "k", StoreID: "s", WebhookSecret: webhookSecret})
	s := &shop{T: t, h: h, db: db, pay: pay, buyer: randHex(t, 32), name: "second" + randHex(t, 6)}
	mustExec(t, db, `INSERT INTO users (pubkey) VALUES ($1)`, s.buyer)
	s.register("first"+randHex(t, 6), s.buyer)
	if err := h.store.AddCredits(context.Background(), s.buyer, partCredit, "test", "test"); err != nil {
		t.Fatal(err)
	}
	return s
}

func (s *shop) register(name, pubkey string) {
	s.Helper()
	if a, err := s.h.store.AtomicRegisterAddress(context.Background(), name, "cloistr.xyz", pubkey, false); err != nil || a == nil {
		s.Fatalf("register %s: %v, %v", name, a, err)
	}
}

func (s *shop) order(ctx context.Context) int {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"username":"`+s.name+`","use_credits":true}`)).WithContext(ctx)
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set(auth.PubkeyContextKey, s.buyer)
	s.h.createPurchaseInvoice(c)
	return w.Code
}

// ordered places the order, leaving the buyer's credit on the invoice.
func (s *shop) ordered() *shop {
	s.Helper()
	if code := s.order(context.Background()); code != http.StatusCreated {
		s.Fatalf("order = %d", code)
	}
	if got := s.pay.invoices[s.pay.last].amount.String(); got != "800" {
		s.Fatalf("invoice is for %s sats, want 800", got)
	}
	s.wantBalance("after ordering", 0)
	// The invoice is recorded on the order, so the abandoned-order sweep
	// leaves its credit alone.
	var recorded int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM address_orders WHERE pubkey = $1 AND invoice_id = $2`,
		s.buyer, s.pay.last).Scan(&recorded); err != nil || recorded != 1 {
		s.Fatalf("orders recording invoice %s = (%d, %v), want 1", s.pay.last, recorded, err)
	}
	return s
}

func (s *shop) deliver(eventType string) int {
	return s.deliverEvent(map[string]any{"type": eventType})
}

func (s *shop) deliverEvent(event map[string]any) int {
	event["invoiceId"] = s.pay.last
	event["metadata"] = s.pay.invoices[s.pay.last].metadata
	body, _ := json.Marshal(event)
	mac := hmac.New(sha256.New, []byte(webhookSecret))
	mac.Write(body)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(body))
	c.Request.Header.Set("BTCPay-Sig", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	s.h.handleBTCPayWebhook(c)
	return w.Code
}

func (s *shop) mustDeliver(eventTypes ...string) {
	s.Helper()
	for _, e := range eventTypes {
		if code := s.deliver(e); code != http.StatusOK {
			s.Fatalf("%s = %d, want 200", e, code)
		}
	}
}

// wantBalance also checks that the history adds up to the balance.
func (s *shop) wantBalance(when string, want int64) {
	s.Helper()
	got, err := s.h.store.GetCredits(context.Background(), s.buyer)
	if err != nil {
		s.Fatal(err)
	}
	var history int64
	if err := s.db.QueryRow(`SELECT COALESCE(SUM(amount_sats), 0) FROM credit_history WHERE pubkey = $1`, s.buyer).Scan(&history); err != nil {
		s.Fatal(err)
	}
	if got != want || history != want {
		s.Errorf("%s: balance %d, history %d; want %d", when, got, history, want)
	}
}

func (s *shop) wantOwner(want string) {
	s.Helper()
	a, err := s.h.store.GetAddressByUsername(context.Background(), s.name, "cloistr.xyz")
	if err != nil {
		s.Fatal(err)
	}
	got := ""
	if a != nil {
		got = a.Pubkey
	}
	if got != want {
		s.Errorf("name is held by %q, want %q", got, want)
	}
}

func TestInvoice_UnpaidReturnsTheCreditOnce(t *testing.T) {
	for _, event := range []string{btcpay.EventInvoiceExpired, btcpay.EventInvoiceInvalid} {
		t.Run(event, func(t *testing.T) {
			s := newShop(t).ordered()
			s.mustDeliver(event)
			s.wantBalance("after "+event, partCredit)
			s.mustDeliver(event, btcpay.EventInvoiceExpired, btcpay.EventInvoiceInvalid)
			s.wantBalance("after repeats", partCredit)
			s.wantOwner("")
		})
	}
}

func TestInvoice_NotCreatedReturnsTheCreditOnce(t *testing.T) {
	t.Run("BTCPay fails, but made the invoice", func(t *testing.T) {
		s := newShop(t)
		s.pay.fail = true
		if code := s.order(context.Background()); code < 500 {
			t.Fatalf("order = %d, want 5xx", code)
		}
		s.wantBalance("after the failure", partCredit)
		s.mustDeliver(btcpay.EventInvoiceExpired)
		s.wantBalance("after that invoice expired", partCredit)
	})
	t.Run("the buyer disconnects", func(t *testing.T) {
		s := newShop(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		s.pay.fail = true
		s.pay.onCreate = cancel
		s.order(ctx)
		s.wantBalance("after disconnecting", partCredit)
	})
}

func TestInvoice_SettledGivesTheNameOnce(t *testing.T) {
	s := newShop(t).ordered()
	s.mustDeliver(btcpay.EventInvoiceSettled)
	s.wantOwner(s.buyer)
	s.wantBalance("after settling", 0)
	s.mustDeliver(btcpay.EventInvoiceSettled, btcpay.EventInvoiceExpired, btcpay.EventInvoiceInvalid)
	s.wantOwner(s.buyer)
	s.wantBalance("after repeats", 0)
}

func TestInvoice_NameTakenReturnsPaymentAndCreditOnce(t *testing.T) {
	for _, before := range [][]string{nil, {btcpay.EventInvoiceExpired}} {
		t.Run(strings.Join(append(before, "settled"), " then "), func(t *testing.T) {
			s := newShop(t).ordered()
			winner := randHex(t, 32)
			mustExec(t, s.db, `INSERT INTO users (pubkey) VALUES ($1)`, winner)
			s.register(s.name, winner)
			s.mustDeliver(before...)
			s.mustDeliver(btcpay.EventInvoiceSettled)
			s.wantBalance("after settling", paidSats+partCredit)
			s.mustDeliver(btcpay.EventInvoiceSettled, btcpay.EventInvoiceExpired)
			s.wantBalance("after repeats", paidSats+partCredit)
			s.wantOwner(winner)
		})
	}
}

func TestInvoice_LatePaymentAfterTheCreditWentBack(t *testing.T) {
	t.Run("credit still there: it is used, and the name given", func(t *testing.T) {
		s := newShop(t).ordered()
		s.mustDeliver(btcpay.EventInvoiceExpired, btcpay.EventInvoiceSettled, btcpay.EventInvoiceSettled)
		s.wantOwner(s.buyer)
		s.wantBalance("after the late payment", 0)
	})
	t.Run("credit spent meanwhile: the payment is credited", func(t *testing.T) {
		s := newShop(t).ordered()
		s.mustDeliver(btcpay.EventInvoiceExpired)
		if err := s.h.store.DeductCredits(context.Background(), s.buyer, partCredit, "test", "spent"); err != nil {
			t.Fatal(err)
		}
		s.mustDeliver(btcpay.EventInvoiceSettled, btcpay.EventInvoiceSettled)
		s.wantOwner("")
		s.wantBalance("after the late payment", paidSats)
	})
	t.Run("BTCPay leaves the invoice expired, paid late", func(t *testing.T) {
		s := newShop(t).ordered()
		s.mustDeliver(btcpay.EventInvoiceExpired)
		s.pay.invoices[s.pay.last].status = "Expired"
		payment := func(after bool) map[string]any {
			return map[string]any{"type": "InvoicePaymentSettled", "afterExpiration": after}
		}
		s.pay.invoices[s.pay.last].additionalStatus = "PaidPartial"
		s.deliverEvent(payment(true))
		s.pay.invoices[s.pay.last].additionalStatus = "PaidLate"
		s.deliverEvent(payment(false))
		s.wantOwner("")
		s.deliverEvent(payment(true))
		s.wantOwner(s.buyer)
		s.mustDeliver(btcpay.EventInvoiceSettled) // an operator marks it settled too
		s.wantOwner(s.buyer)
		s.wantBalance("after the late payment", 0)
	})
}

func TestInvoice_ConcurrentDeliveries(t *testing.T) {
	s := newShop(t).ordered()
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		event := []string{btcpay.EventInvoiceSettled, btcpay.EventInvoiceExpired, btcpay.EventInvoiceInvalid}[i%3]
		wg.Add(1)
		go func() {
			defer wg.Done()
			if code := s.deliver(event); code != http.StatusOK {
				t.Errorf("%s = %d", event, code)
			}
		}()
	}
	wg.Wait()
	s.wantOwner(s.buyer)
	s.wantBalance("afterwards", 0)
}

func TestTopUp_SettledInvoiceGrantsOnce(t *testing.T) {
	for name, deliveries := range map[string]func(*shop){
		"twice in a row": func(s *shop) { s.mustDeliver(btcpay.EventInvoiceSettled, btcpay.EventInvoiceSettled) },
		"at the same time": func(s *shop) {
			var wg sync.WaitGroup
			for i := 0; i < 8; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					if code := s.deliver(btcpay.EventInvoiceSettled); code != http.StatusOK {
						s.Errorf("settled = %d", code)
					}
				}()
			}
			wg.Wait()
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newShop(t)
			product := "topup_" + randHex(t, 6)
			mustExec(t, s.db, `INSERT INTO products (id, display_name, price_sats, product_type, grants_quota_increases)
				VALUES ($1, 'Storage', 500, 'one_time', '{"storage_bytes": 1024, "expires_days": 30}')`, product)
			s.pay.invoices[s.pay.last] = &fakeInvoice{amount: "500", status: "Settled",
				metadata: map[string]any{MetaKind: KindProduct, MetaProductID: product, MetaPubkey: s.buyer}}
			deliveries(s)

			var grants, size int
			var source, reference sql.NullString
			var expires sql.NullTime
			if err := s.db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(bytes), 0), MIN(source), MIN(reference_id), MIN(expires_at)
				FROM quota_grants WHERE pubkey = $1`, s.buyer).Scan(&grants, &size, &source, &reference, &expires); err != nil {
				t.Fatal(err)
			}
			if grants != 1 || size != 1024 || source.String != "topup" || reference.String != s.pay.last {
				t.Errorf("%d grants, %d bytes, source %q, reference %q; want one of 1024 from topup for %s",
					grants, size, source.String, reference.String, s.pay.last)
			}
			if d := time.Until(expires.Time); d < 29*24*time.Hour || d > 31*24*time.Hour {
				t.Errorf("expires in %s, want 30 days", d)
			}
		})
	}
}

// partlyPaid leaves the invoice expired with sats of it paid on chain.
func (s *shop) partlyPaid(sats string) *shop {
	inv := s.pay.invoices[s.pay.last]
	inv.status, inv.additionalStatus, inv.paidBTC = "Expired", "PaidPartial", sats
	return s
}

func (s *shop) paidAfterExpiry() int {
	return s.deliverEvent(map[string]any{"type": btcpay.EventInvoicePaymentSettled, "afterExpiration": true})
}

func TestInvoice_PartPaymentIsCreditedOnExpiry(t *testing.T) {
	s := newShop(t).ordered().partlyPaid("0.000003")
	s.mustDeliver(btcpay.EventInvoiceExpired)
	s.wantBalance("after expiry", partCredit+300)
	s.mustDeliver(btcpay.EventInvoiceExpired, btcpay.EventInvoiceInvalid)
	s.wantBalance("after repeats", partCredit+300)

	s.partlyPaid("0.000005") // more arrives, still short
	if code := s.paidAfterExpiry(); code != http.StatusOK {
		t.Fatalf("payment = %d", code)
	}
	s.mustDeliver(btcpay.EventInvoiceExpired)
	s.wantBalance("after a second part", partCredit+500)
	s.wantOwner("")
}

func TestInvoice_PartPaymentThenTheRest(t *testing.T) {
	paidInFull := func(s *shop) {
		s.Helper()
		s.pay.invoices[s.pay.last].additionalStatus = "PaidLate"
		s.pay.invoices[s.pay.last].paidBTC = "0.000008"
		if code := s.paidAfterExpiry(); code != http.StatusOK {
			s.Fatalf("payment = %d", code)
		}
	}
	t.Run("the name is given", func(t *testing.T) {
		s := newShop(t).ordered().partlyPaid("0.000005")
		s.mustDeliver(btcpay.EventInvoiceExpired)
		paidInFull(s)
		s.wantOwner(s.buyer)
		s.wantBalance("after paying the rest", 0)
		s.mustDeliver(btcpay.EventInvoiceSettled, btcpay.EventInvoiceExpired)
		s.wantBalance("after repeats", 0)
	})
	t.Run("the name was taken", func(t *testing.T) {
		s := newShop(t).ordered().partlyPaid("0.000005")
		winner := randHex(t, 32)
		mustExec(t, s.db, `INSERT INTO users (pubkey) VALUES ($1)`, winner)
		s.register(s.name, winner)
		s.mustDeliver(btcpay.EventInvoiceExpired)
		paidInFull(s)
		s.wantOwner(winner)
		s.wantBalance("after paying the rest", paidSats+partCredit)
	})
	t.Run("the credit was spent meanwhile", func(t *testing.T) {
		s := newShop(t).ordered().partlyPaid("0.000003")
		s.mustDeliver(btcpay.EventInvoiceExpired)
		if err := s.h.store.DeductCredits(context.Background(), s.buyer, partCredit+300, "test", "spent"); err != nil {
			t.Fatal(err)
		}
		paidInFull(s)
		s.wantOwner("")
		s.wantBalance("after paying the rest", paidSats-300)
	})
}
