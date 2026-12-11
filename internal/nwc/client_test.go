package nwc

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/nbd-wtf/go-nostr"
	"github.com/nbd-wtf/go-nostr/nip04"
	"github.com/nbd-wtf/go-nostr/nip44"
)

// walletClient is connected to a relay where a wallet answers every request
// with the content reply returns.
func walletClient(t *testing.T, reply func(walletSK, clientPK string) string) *Client {
	t.Helper()
	walletSK := nostr.GeneratePrivateKey()
	walletPK, _ := nostr.GetPublicKey(walletSK)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = ws.CloseNow() }()
		send := func(msg ...any) {
			b, _ := json.Marshal(msg)
			_ = ws.Write(r.Context(), websocket.MessageText, b)
		}
		var subID string
		for {
			_, data, err := ws.Read(r.Context())
			if err != nil {
				return
			}
			var msg []json.RawMessage
			var kind string
			if json.Unmarshal(data, &msg) != nil || len(msg) < 2 || json.Unmarshal(msg[0], &kind) != nil {
				continue
			}
			switch kind {
			case "REQ":
				_ = json.Unmarshal(msg[1], &subID)
				send("EOSE", subID)
			case "EVENT":
				var req nostr.Event
				if err := json.Unmarshal(msg[1], &req); err != nil {
					t.Errorf("request event: %v", err)
					return
				}
				resp := nostr.Event{
					Kind: KindNWCResponse, CreatedAt: nostr.Now(), Content: reply(walletSK, req.PubKey),
					Tags: nostr.Tags{{"p", req.PubKey}, {"e", req.ID}},
				}
				if err := resp.Sign(walletSK); err != nil {
					t.Errorf("sign: %v", err)
					return
				}
				send("OK", req.ID, true, "")
				send("EVENT", subID, resp)
			}
		}
	}))
	t.Cleanup(srv.Close)

	c, err := NewClient(ConnectionConfig{
		WalletPubkey: walletPK, RelayURL: "ws" + strings.TrimPrefix(srv.URL, "http"), Secret: nostr.GeneratePrivateKey(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c
}

func makeInvoice(c *Client, wait time.Duration) (*MakeInvoiceResponse, error) {
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	return c.MakeInvoice(ctx, MakeInvoiceRequest{Amount: 1000})
}

func TestMakeInvoice_ReadsTheWalletsReply(t *testing.T) {
	const result = `{"result_type":"make_invoice","result":{"invoice":"lnbc1","payment_hash":"abc"}}`
	for name, encrypt := range map[string]func(walletSK, clientPK string) (string, error){
		"NIP-44": func(sk, pk string) (string, error) {
			key, err := nip44.GenerateConversationKey(pk, sk)
			if err != nil {
				return "", err
			}
			return nip44.Encrypt(result, key)
		},
		"NIP-04": func(sk, pk string) (string, error) {
			key, err := nip04.ComputeSharedSecret(pk, sk)
			if err != nil {
				return "", err
			}
			return nip04.Encrypt(result, key)
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := walletClient(t, func(sk, pk string) string {
				content, err := encrypt(sk, pk)
				if err != nil {
					t.Errorf("encrypt: %v", err)
				}
				return content
			})
			got, err := makeInvoice(c, 10*time.Second)
			if err != nil || got.Invoice != "lnbc1" {
				t.Fatalf("MakeInvoice = %+v, %v", got, err)
			}
		})
	}
}

// Replies are read in a goroutine of their own, so a panic there ends the
// process. On the old code each of these but the empty ciphertext did.
func TestMakeInvoice_MalformedReplyIsAnError(t *testing.T) {
	b64 := func(n int) string { return base64.StdEncoding.EncodeToString(make([]byte, n)) }
	for name, content := range map[string]string{
		"NIP-04 short IV":          b64(16) + "?iv=" + b64(8),
		"NIP-04 long IV":           b64(16) + "?iv=" + b64(17),
		"NIP-04 empty IV":          b64(16) + "?iv=",
		"NIP-04 partial block":     b64(15) + "?iv=" + b64(16),
		"NIP-04 empty ciphertext":  "?iv=" + b64(16),
		"NIP-44 only line feeds":   strings.Repeat("\n", 132),
		"NIP-44 only line returns": strings.Repeat("\r", 132),
	} {
		t.Run(name, func(t *testing.T) {
			c := walletClient(t, func(string, string) string { return content })
			if got, err := makeInvoice(c, 500*time.Millisecond); err == nil {
				t.Fatalf("MakeInvoice = %+v, want an error", got)
			}
		})
	}
}

func TestDecryptNIP04_RefusesWhatTheLibraryCannotRead(t *testing.T) {
	key := make([]byte, 32)
	valid, err := nip04.Encrypt("hello", key)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := decryptNIP04(valid, key); err != nil || got != "hello" {
		t.Fatalf("valid = %q, %v", got, err)
	}
	b64 := func(n int) string { return base64.StdEncoding.EncodeToString(make([]byte, n)) }
	for name, content := range map[string]string{
		"an IV of 8 bytes":   b64(16) + "?iv=" + b64(8),
		"an IV of 17 bytes":  b64(16) + "?iv=" + b64(17),
		"no IV":              b64(16) + "?iv=",
		"15 bytes of cipher": b64(15) + "?iv=" + b64(16),
		"17 bytes of cipher": b64(17) + "?iv=" + b64(16),
		"no cipher":          "?iv=" + b64(16),
		"no IV separator":    b64(16),
		"two IV separators":  b64(16) + "?iv=" + b64(16) + "?iv=" + b64(16),
	} {
		if got, err := decryptNIP04(content, key); err == nil {
			t.Errorf("%s = %q, want an error", name, got)
		}
	}
}

func TestDecryptNIP44_RefusesWhatTheLibraryCannotRead(t *testing.T) {
	var key [32]byte
	valid, err := nip44.Encrypt("hello", key)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := decryptNIP44(valid, key); err != nil || got != "hello" {
		t.Fatalf("valid = %q, %v", got, err)
	}
	for name, content := range map[string]string{
		"a line break inside":   valid[:40] + "\n" + valid[40:],
		"a return inside":       valid[:40] + "\r" + valid[40:],
		"98 bytes once decoded": base64.StdEncoding.EncodeToString(append([]byte{2}, make([]byte, 97)...)),
	} {
		if got, err := decryptNIP44(content, key); err == nil {
			t.Errorf("%s = %q, want an error", name, got)
		}
	}
}

// Whatever else goes wrong reading a reply fails that request only.
func TestReadResponses_PanicBecomesAnError(t *testing.T) {
	c, err := NewClient(ConnectionConfig{Secret: nostr.GeneratePrivateKey()})
	if err != nil {
		t.Fatal(err)
	}
	events := make(chan *nostr.Event, 1)
	events <- nil // handleResponse dereferences it
	respChan, errChan := make(chan *NWCResponse, 1), make(chan error, 1)
	c.readResponses(events, respChan, errChan)
	select {
	case err := <-errChan:
		if !errors.Is(err, ErrBadResponse) {
			t.Fatalf("err = %v, want ErrBadResponse", err)
		}
	default:
		t.Fatal("no error was reported")
	}
}
