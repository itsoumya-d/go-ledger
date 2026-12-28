package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"time"
)

type fundRequest struct {
	AmountCents int64 `json:"amount_cents"`
}

type createSubscriptionRequest struct {
	AccountID string `json:"account_id"`
	PlanID    string `json:"plan_id"`
	TrialDays int    `json:"trial_days"`
}

type createIntentRequest struct {
	AccountID   string `json:"account_id"`
	AmountCents int64  `json:"amount_cents"`
	Currency    string `json:"currency"`
}

type createRatedInvoiceRequest struct {
	AccountID   string `json:"account_id"`
	PlanID      string `json:"plan_id"`
	PeriodStart string `json:"period_start"`
	PeriodEnd   string `json:"period_end"`
	UsageUnits  int64  `json:"usage_units"`
	ActiveDays  int    `json:"active_days"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, ErrInvalid):
		status = http.StatusBadRequest
	case errors.Is(err, ErrNotFound):
		status = http.StatusNotFound
	case errors.Is(err, ErrIdempotencyConflict):
		status = http.StatusConflict
	case errors.Is(err, ErrInsufficientFunds):
		status = http.StatusUnprocessableEntity
	case errors.Is(err, ErrUnauthorized):
		status = http.StatusUnauthorized
	case errors.Is(err, ErrConsentNotFound), errors.Is(err, ErrPaymentNotFound):
		status = http.StatusNotFound
	case errors.Is(err, ErrConsentNotAuthorised):
		status = http.StatusForbidden
	}
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

func newServer(store *Store) http.Handler {
	bus := NewEventBusFromEnv(context.Background())
	var audit *PostgresAuditStore
	if dsn := os.Getenv("DATABASE_URL"); dsn != "" {
		if store, err := NewPostgresAuditStore(dsn); err == nil {
			if err := store.Init(context.Background()); err == nil {
				audit = store
				log.Printf("audit store: PostgreSQL enabled")
			} else {
				log.Printf("audit store: PostgreSQL init failed: %v", err)
			}
		} else {
			log.Printf("audit store: PostgreSQL unavailable: %v", err)
		}
	}
	openBanking := NewOpenBankingService(store, bus, audit)
	rating := NewRatingService()
	subscriptions := NewSubscriptionService(os.Getenv("STRIPE_WEBHOOK_SECRET"))
	loyalty := NewLoyaltyService()
	metrics := NewMetrics()
	outboxStore := NewMemoryOutboxStore()
	outboxDispatcher := NewOutboxDispatcher(outboxStore, bus, metrics)

	// enqueueOnce writes a ledger event to the outbox. It is called from inside the
	// state transition it describes, so a replayed capture never reaches it.
	enqueueOnce := func(event Event) error {
		_, created, err := outboxStore.EnqueueOnce(context.Background(), event, 3)
		if err != nil {
			return err
		}
		if created {
			metrics.RecordOutboxEnqueued(event.Type)
		}
		return nil
	}
	capturePayment := func(id string) (*PaymentIntent, error) {
		return store.CaptureWith(id, func(intent PaymentIntent) error {
			return enqueueOnce(Event{
				Type: "payment.captured",
				ID:   "evt_" + intent.ID,
				Payload: map[string]any{
					"intent_id":    intent.ID,
					"account_id":   intent.AccountID,
					"amount_cents": intent.AmountCents,
					"currency":     intent.Currency,
				},
				Time: time.Now().UTC(),
			})
		})
	}

	mux := http.NewServeMux()
	registerLoyaltyRoutes(mux, loyalty)
	registerOutboxRoutes(mux, outboxStore, outboxDispatcher, metrics)

	mux.HandleFunc("POST /v1/accounts/{accountID}/fund", func(w http.ResponseWriter, r *http.Request) {
		var req fundRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, ErrInvalid)
			return
		}
		if err := store.Fund(r.PathValue("accountID"), req.AmountCents); err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"account_id":    r.PathValue("accountID"),
			"balance_cents": store.Balance(r.PathValue("accountID")),
		})
	})

	mux.HandleFunc("POST /v1/payment_intents", func(w http.ResponseWriter, r *http.Request) {
		var req createIntentRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, ErrInvalid)
			return
		}
		intent, created, err := store.CreateIntent(r.Header.Get("Idempotency-Key"), req.AccountID, req.AmountCents, req.Currency)
		if err != nil {
			writeError(w, err)
			return
		}
		status := http.StatusOK
		if created {
			status = http.StatusCreated
		}
		writeJSON(w, status, store.Snapshot(intent))
	})

	mux.HandleFunc("POST /v1/payment_intents/{intentID}/capture", func(w http.ResponseWriter, r *http.Request) {
		intent, err := capturePayment(r.PathValue("intentID"))
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, store.Snapshot(intent))
	})

	mux.HandleFunc("GET /v1/accounts/{accountID}/balance", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"account_id":    r.PathValue("accountID"),
			"balance_cents": store.Balance(r.PathValue("accountID")),
		})
	})

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})

	mux.HandleFunc("GET /v1/plans", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, rating.Plans())
	})

	mux.HandleFunc("POST /v1/rated_invoices", func(w http.ResponseWriter, r *http.Request) {
		var req createRatedInvoiceRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, ErrInvalid)
			return
		}
		invoice, created, err := rating.CreateInvoice(
			r.Header.Get("Idempotency-Key"),
			req.AccountID,
			req.PlanID,
			req.PeriodStart,
			req.PeriodEnd,
			req.UsageUnits,
			req.ActiveDays,
		)
		if err != nil {
			writeError(w, err)
			return
		}
		status := http.StatusOK
		if created {
			status = http.StatusCreated
		}
		writeJSON(w, status, invoice)
	})

	mux.HandleFunc("GET /v1/rated_invoices", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, rating.Invoices(r.URL.Query().Get("account_id")))
	})

	mux.HandleFunc("GET /v1/rated_invoices/{invoiceID}", func(w http.ResponseWriter, r *http.Request) {
		invoice, ok := rating.Invoice(r.PathValue("invoiceID"))
		if !ok {
			writeError(w, fmt.Errorf("%w: rated invoice", ErrNotFound))
			return
		}
		writeJSON(w, http.StatusOK, invoice)
	})

	mux.HandleFunc("POST /v1/rated_invoices/{invoiceID}/capture", func(w http.ResponseWriter, r *http.Request) {
		invoice, err := rating.CaptureInvoiceWith(r.PathValue("invoiceID"), store, func(invoice RatedInvoice) error {
			return enqueueOnce(Event{
				Type: "invoice.captured",
				ID:   "evt_" + invoice.ID,
				Payload: map[string]any{
					"invoice_id": invoice.ID,
					"account_id": invoice.AccountID,
					"total":      invoice.TotalCents,
				},
				Time: time.Now().UTC(),
			})
		})
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, invoice)
	})

	mux.HandleFunc("POST /v1/subscriptions", func(w http.ResponseWriter, r *http.Request) {
		var req createSubscriptionRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, ErrInvalid)
			return
		}
		sub, created, err := subscriptions.CreateSubscription(
			r.Header.Get("Idempotency-Key"),
			req.AccountID,
			req.PlanID,
			req.TrialDays,
		)
		if err != nil {
			writeError(w, err)
			return
		}
		status := http.StatusOK
		if created {
			status = http.StatusCreated
		}
		writeJSON(w, status, sub)
	})

	mux.HandleFunc("GET /v1/subscriptions/{subID}", func(w http.ResponseWriter, r *http.Request) {
		sub, err := subscriptions.GetSubscription(r.PathValue("subID"))
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, sub)
	})

	mux.HandleFunc("GET /v1/accounts/{accountID}/entitlements", func(w http.ResponseWriter, r *http.Request) {
		plan := r.URL.Query().Get("plan_id")
		ok, err := subscriptions.VerifyEntitlement(r.PathValue("accountID"), plan)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"account_id": r.PathValue("accountID"),
			"entitled":   ok,
			"plan_id":    plan,
		})
	})

	mux.HandleFunc("POST /v1/webhooks/stripe", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			writeError(w, ErrInvalid)
			return
		}
		sig := r.Header.Get("Stripe-Signature")
		if sig == "" {
			sig = r.Header.Get("X-Signature")
		}
		evtID, processed, err := subscriptions.ProcessWebhookEvent(sig, body)
		if err != nil {
			if errors.Is(err, ErrInvalidSignature) {
				writeError(w, ErrUnauthorized)
				return
			}
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"event_id":  evtID,
			"processed": processed,
		})
	})

	mux.Handle("/graphql", graphQLHandlerWithCapture(store, capturePayment))
	mux.Handle("/openbanking/", openBankingHandler(openBanking))
	mux.Handle("/metrics", metrics.Handler())

	return metrics.Middleware(mux)
}

func main() {
	store := NewStore()
	_ = store.Fund("customer_demo", 10_000)
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	log.Printf("go-ledger listening on :%s", port)
	if err := http.ListenAndServe(":"+port, newServer(store)); err != nil {
		log.Fatal(err)
	}
}
