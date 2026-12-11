package api

import (
	"errors"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"time"

	"github.com/gin-gonic/gin"

	"git.aegis-hq.xyz/coldforge/cloistr-me/internal/btcpay"
	"git.aegis-hq.xyz/coldforge/cloistr-me/internal/storage"
)

// handleBTCPayWebhook processes BTCPay webhook notifications
// This handles invoice settlement events for username registration
func (h *Handler) handleBTCPayWebhook(c *gin.Context) {
	ctx := c.Request.Context()

	// Read body for signature verification
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		slog.Error("failed to read webhook body", "error", err)
		c.JSON(http.StatusBadRequest, gin.H{"error": "Failed to read body"})
		return
	}

	// Verify webhook signature
	signature := c.GetHeader("BTCPay-Sig")
	if !h.btcpay.VerifyWebhookSignature(body, signature) {
		slog.Warn("invalid webhook signature", "signature", signature)
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Invalid signature"})
		return
	}

	// Parse webhook event
	event, err := h.btcpay.ParseWebhookEvent(body)
	if err != nil {
		slog.Error("failed to parse webhook event", "error", err)
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid event format"})
		return
	}

	slog.Info("received BTCPay webhook",
		"type", event.Type,
		"invoice_id", event.InvoiceID,
		"store_id", event.StoreID,
	)

	// Address orders (invoices minted with an order id) also act on an
	// invoice that went unpaid, and on a payment that arrived after expiry.
	orderID, _ := event.Metadata[MetaOrderID].(string)
	switch event.Type {
	case btcpay.EventInvoiceSettled:
	case btcpay.EventInvoiceExpired, btcpay.EventInvoiceInvalid:
		if orderID == "" {
			c.JSON(http.StatusOK, gin.H{"status": "ignored", "type": event.Type})
			return
		}
		h.handleUnpaidOrder(c, event, orderID)
		return
	case btcpay.EventInvoicePaymentSettled:
		if orderID == "" || !event.AfterExpiration {
			c.JSON(http.StatusOK, gin.H{"status": "ignored", "type": event.Type})
			return
		}
	default:
		// Acknowledge other events but don't process
		c.JSON(http.StatusOK, gin.H{"status": "ignored", "type": event.Type})
		return
	}

	pubkey, ok := event.Metadata[MetaPubkey].(string)
	if !ok || pubkey == "" {
		slog.Error("webhook missing pubkey in metadata", "invoice_id", event.InvoiceID)
		c.JSON(http.StatusOK, gin.H{"status": "error", "message": "Missing pubkey"})
		return
	}

	// Dispatch on WHAT was bought. This used to read metadata["username"] and
	// nothing else, so a settled invoice for any other product logged
	// "Missing username" and dropped the payment — which is why the storage
	// top-ups have been priced in the catalog since migration 006 with no way to
	// sell them.
	switch settlementKind(event.Metadata) {
	case KindProduct:
		productID, _ := event.Metadata[MetaProductID].(string)
		outcome, err := h.settleProduct(ctx, event.InvoiceID, pubkey, productID, time.Now())
		if err != nil {
			// 500, deliberately: BTCPay retries on a non-2xx, and a retry is
			// exactly what we want when the grant failed. Answering 200 here
			// would take the user's money and lose the thing they bought.
			slog.Error("product settlement failed",
				"invoice_id", event.InvoiceID, "product_id", productID,
				"pubkey", pubkey, "error", err)
			c.JSON(http.StatusInternalServerError, gin.H{"status": "error", "message": "Settlement failed"})
			return
		}
		resp := gin.H{"status": outcome.Status, "message": outcome.Message}
		for k, v := range outcome.Detail {
			resp[k] = v
		}
		c.JSON(http.StatusOK, resp)
		return

	case KindAddress:
		// falls through to the address flow below

	default:
		slog.Error("webhook metadata names nothing purchasable",
			"invoice_id", event.InvoiceID, "metadata_keys", metadataKeys(event.Metadata))
		c.JSON(http.StatusOK, gin.H{"status": "error", "message": "Unrecognised invoice metadata"})
		return
	}

	username, ok := event.Metadata[MetaUsername].(string)
	if !ok || username == "" {
		slog.Error("webhook missing username in metadata", "invoice_id", event.InvoiceID)
		c.JSON(http.StatusOK, gin.H{"status": "error", "message": "Missing username"})
		return
	}

	// The amount is what the buyer gets credited if they cannot have the
	// name. Without it a race loss would credit 0 and answer 200, keeping the
	// money; so a failed lookup is a 500 and BTCPay redelivers. Every failure
	// below that would leave a payer with neither the name nor the credit is a
	// 500 for the same reason, and the credit is once per invoice so a
	// redelivery cannot pay out twice.
	invoice, err := h.btcpay.GetInvoice(ctx, event.InvoiceID)
	if err != nil {
		slog.Error("failed to get invoice details", "invoice_id", event.InvoiceID, "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"status": "error", "message": "Invoice lookup failed"})
		return
	}
	amountSats := int64(invoice.Amount)

	if event.Type == btcpay.EventInvoicePaymentSettled &&
		(invoice.Status != btcpay.StatusExpired || invoice.AdditionalStatus != btcpay.AdditionalStatusPaidLate) {
		// A payment after expiry that does not yet cover the invoice: credit
		// it, as on expiry.
		if invoice.Status == btcpay.StatusExpired && invoice.AdditionalStatus == btcpay.AdditionalStatusPaidPartial {
			if !h.creditPartPayment(c, event.InvoiceID, orderID) {
				return
			}
		}
		c.JSON(http.StatusOK, gin.H{"status": "ignored", "message": "Invoice not fully paid"})
		return
	}

	if orderID != "" {
		h.settleOrder(c, event, orderID, username, amountSats)
		return
	}

	// Attempt atomic registration (race-based: first payment wins)
	addr, err := h.store.AtomicRegisterAddress(ctx, username, h.cfg.Domain, pubkey, false)
	if err != nil {
		slog.Error("failed to register address",
			"username", username,
			"pubkey", pubkey,
			"invoice_id", event.InvoiceID,
			"error", err,
		)
		// Credit the user since we couldn't register
		if amountSats > 0 {
			if _, err := h.store.AddInvoiceCreditOnce(ctx, pubkey, amountSats, storage.CreditReasonRegistrationError, event.InvoiceID); err != nil {
				slog.Error("failed to credit user after error", "pubkey", pubkey, "invoice_id", event.InvoiceID, "error", err)
				c.JSON(http.StatusInternalServerError, gin.H{"status": "error", "message": "Credit failed"})
				return
			}
		}
		c.JSON(http.StatusOK, gin.H{"status": "error", "message": "Registration failed, credited"})
		return
	}

	if addr == nil {
		// Username was taken (race loss) - credit the user
		slog.Info("username taken, crediting user",
			"username", username,
			"pubkey", pubkey,
			"amount_sats", amountSats,
			"invoice_id", event.InvoiceID,
		)
		if amountSats > 0 {
			credited, err := h.store.AddInvoiceCreditOnce(ctx, pubkey, amountSats, storage.CreditReasonRaceLoss, event.InvoiceID)
			if err != nil {
				slog.Error("failed to credit user after race loss", "pubkey", pubkey, "invoice_id", event.InvoiceID, "error", err)
				c.JSON(http.StatusInternalServerError, gin.H{"status": "error", "message": "Credit failed"})
				return
			}
			if !credited {
				slog.Info("race loss already credited for this invoice", "invoice_id", event.InvoiceID)
			}
		}
		c.JSON(http.StatusOK, gin.H{
			"status":   "race_loss",
			"credited": amountSats,
			"message":  "Username taken, payment credited",
		})
		return
	}

	// Registration successful
	slog.Info("address registered via BTCPay",
		"username", username,
		"pubkey", pubkey,
		"invoice_id", event.InvoiceID,
		"amount_sats", amountSats,
	)

	// Auto-configure Lightning proxy if the invoice carried an address.
	if lnAddr, _ := event.Metadata[MetaLightningAddress].(string); lnAddr != "" {
		h.autoConfigureLightning(ctx, addr.ID, pubkey, &lnAddr, username)
	}
	c.JSON(http.StatusOK, gin.H{
		"status":   "registered",
		"username": username,
		"address":  username + "@" + h.cfg.Domain,
	})
}

// metadataKeys lists the metadata key names for a log line, without the values —
// invoice metadata carries a pubkey and should not be dumped wholesale.
func metadataKeys(meta map[string]any) []string {
	keys := make([]string, 0, len(meta))
	for k := range meta {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// handleUnpaidOrder gives an order's credit back when its invoice expired or
// is invalid, and credits whatever was paid towards an invoice that expired
// partly paid. The order stays open for a late payment.
func (h *Handler) handleUnpaidOrder(c *gin.Context, event *btcpay.WebhookEvent, orderID string) {
	invoiceID := event.InvoiceID
	returned, err := h.store.ReturnOrderCredit(c.Request.Context(), orderID)
	if errors.Is(err, storage.ErrOrderNotFound) {
		slog.Error("webhook names an unknown order", "invoice_id", invoiceID, "order_id", orderID)
		c.JSON(http.StatusOK, gin.H{"status": "error", "message": "Unknown order"})
		return
	}
	if err != nil {
		// 500 so BTCPay redelivers: the credit is still taken.
		slog.Error("failed to return order credit", "invoice_id", invoiceID, "order_id", orderID, "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"status": "error", "message": "Credit return failed"})
		return
	}
	if returned > 0 {
		slog.Info("order credit returned", "invoice_id", invoiceID, "order_id", orderID, "amount_sats", returned)
	}
	// After the credit, so a BTCPay outage does not hold it back; a
	// redelivery returns nothing twice.
	if event.Type == btcpay.EventInvoiceExpired {
		invoice, err := h.btcpay.GetInvoice(c.Request.Context(), invoiceID)
		if err != nil {
			slog.Error("failed to get invoice details", "invoice_id", invoiceID, "error", err)
			c.JSON(http.StatusInternalServerError, gin.H{"status": "error", "message": "Invoice lookup failed"})
			return
		}
		if invoice.AdditionalStatus == btcpay.AdditionalStatusPaidPartial && !h.creditPartPayment(c, invoiceID, orderID) {
			return
		}
	}
	c.JSON(http.StatusOK, gin.H{"status": "credit_returned", "credited": returned})
}

// settleOrder ends a paid order: the name, or the sats back as credit.
func (h *Handler) settleOrder(c *gin.Context, event *btcpay.WebhookEvent, orderID, username string, paidSats int64) {
	ctx := c.Request.Context()
	res, err := h.store.SettleAddressOrder(ctx, orderID, event.InvoiceID, h.cfg.Domain, paidSats)
	if err != nil {
		// 500 so BTCPay redelivers: nothing was committed.
		slog.Error("failed to settle order", "invoice_id", event.InvoiceID, "order_id", orderID, "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"status": "error", "message": "Settlement failed"})
		return
	}
	if res.Already {
		c.JSON(http.StatusOK, gin.H{"status": "already_settled", "outcome": res.Outcome})
		return
	}
	if res.Outcome == storage.OrderCredited {
		slog.Info("order credited instead of registered",
			"username", username, "invoice_id", event.InvoiceID, "order_id", orderID,
			"reason", res.Reason, "credited_sats", res.CreditedSats)
		c.JSON(http.StatusOK, gin.H{
			"status":   res.Reason,
			"credited": res.CreditedSats,
			"message":  "Username not registered, payment credited",
		})
		return
	}
	slog.Info("address registered via BTCPay",
		"username", username, "invoice_id", event.InvoiceID, "order_id", orderID, "amount_sats", paidSats)
	if lnAddr, _ := event.Metadata[MetaLightningAddress].(string); lnAddr != "" {
		h.autoConfigureLightning(ctx, res.Address.ID, res.Address.Pubkey, &lnAddr, username)
	}
	c.JSON(http.StatusOK, gin.H{
		"status":   "registered",
		"username": username,
		"address":  username + "@" + h.cfg.Domain,
	})
}

// creditPartPayment credits what has been paid towards an expired order's
// invoice. On failure it answers 500, so BTCPay redelivers, and returns false.
func (h *Handler) creditPartPayment(c *gin.Context, invoiceID, orderID string) bool {
	ctx := c.Request.Context()
	paid, err := h.btcpay.PaidSats(ctx, invoiceID)
	if err == nil {
		var credited int64
		credited, err = h.store.CreditOrderPartPayment(ctx, orderID, invoiceID, paid)
		if err == nil {
			if credited > 0 {
				slog.Info("part payment credited", "invoice_id", invoiceID, "order_id", orderID, "amount_sats", credited)
			}
			return true
		}
	}
	if errors.Is(err, storage.ErrOrderNotFound) {
		slog.Error("webhook names an unknown order", "invoice_id", invoiceID, "order_id", orderID)
		c.JSON(http.StatusOK, gin.H{"status": "error", "message": "Unknown order"})
		return false
	}
	slog.Error("failed to credit part payment", "invoice_id", invoiceID, "order_id", orderID, "error", err)
	c.JSON(http.StatusInternalServerError, gin.H{"status": "error", "message": "Part payment credit failed"})
	return false
}
