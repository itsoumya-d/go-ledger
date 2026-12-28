package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// These tests go through the real HTTP server, because the outbox events are
// written by the wiring in newServer, not by the Store on its own.

func captureServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(newServer(NewStore()))
	t.Cleanup(srv.Close)
	if status, body := call(srv, http.MethodPost, "/v1/accounts/acct_evt/fund", "", `{"amount_cents":1000000}`); status != http.StatusOK {
		t.Fatalf("fund = %d %s", status, body)
	}
	return srv
}

func call(srv *httptest.Server, method, path, key, body string) (int, string) {
	req, err := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
	if err != nil {
		return 0, err.Error()
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, strings.TrimSpace(string(b))
}

func createPayment(t *testing.T, srv *httptest.Server, key string, cents int) string {
	t.Helper()
	status, body := call(srv, http.MethodPost, "/v1/payment_intents", key,
		fmt.Sprintf(`{"account_id":"acct_evt","amount_cents":%d,"currency":"USD"}`, cents))
	var intent PaymentIntent
	if err := json.Unmarshal([]byte(body), &intent); err != nil || status != http.StatusCreated {
		t.Fatalf("create = %d %s", status, body)
	}
	return intent.ID
}

func wantEnqueued(t *testing.T, srv *httptest.Server, want int) {
	t.Helper()
	_, body := call(srv, http.MethodGet, "/v1/outbox/stats", "", "")
	var stats OutboxStats
	if err := json.Unmarshal([]byte(body), &stats); err != nil {
		t.Fatal(err)
	}
	if stats.TotalEnqueued != want {
		t.Fatalf("outbox holds %d events, want %d", stats.TotalEnqueued, want)
	}
}

func wantPostingCount(t *testing.T, srv *httptest.Server, intentID string, want int) {
	t.Helper()
	_, body := call(srv, http.MethodPost, "/graphql", "", `{"query":"{ postings { intentId } }"}`)
	if got := strings.Count(body, `"`+intentID+`"`); got != want {
		t.Fatalf("journal holds %d postings for %s, want %d: %s", got, intentID, want, body)
	}
}

func TestConcurrentCaptureQueuesOneEvent(t *testing.T) {
	const captures = 50
	srv := captureServer(t)
	id := createPayment(t, srv, "evt-concurrent", 4900)

	bodies := make([]string, captures)
	var wg sync.WaitGroup
	for i := range bodies {
		wg.Add(1)
		go func() {
			defer wg.Done()
			status, body := call(srv, http.MethodPost, "/v1/payment_intents/"+id+"/capture", "", "")
			bodies[i] = fmt.Sprintf("%d %s", status, body)
		}()
	}
	wg.Wait()

	for _, body := range bodies {
		if body != bodies[0] || !strings.HasPrefix(body, "200 ") {
			t.Fatalf("captures answered differently: %q and %q", bodies[0], body)
		}
	}
	wantPostingCount(t, srv, id, 2)
	wantEnqueued(t, srv, 1)
	_, metrics := call(srv, http.MethodGet, "/metrics", "", "")
	if !strings.Contains(metrics+"\n", `ledger_outbox_enqueued_total{event_type="payment.captured"} 1`+"\n") {
		t.Fatal("ledger_outbox_enqueued_total should count one payment.captured")
	}
}

func TestCaptureReplayQueuesNothing(t *testing.T) {
	srv := captureServer(t)
	path := "/v1/payment_intents/" + createPayment(t, srv, "evt-replay", 100) + "/capture"

	_, first := call(srv, http.MethodPost, path, "", "")
	wantEnqueued(t, srv, 1)
	if _, replay := call(srv, http.MethodPost, path, "", ""); replay != first {
		t.Fatalf("replay = %s, want %s", replay, first)
	}
	wantEnqueued(t, srv, 1)

	// Still nothing once the first event has left the outbox.
	_, _ = call(srv, http.MethodPost, "/v1/outbox/flush", "", "")
	_, _ = call(srv, http.MethodPost, path, "", "")
	wantEnqueued(t, srv, 1)
}

func TestFailedCaptureQueuesNothing(t *testing.T) {
	srv := captureServer(t)
	path := "/v1/payment_intents/" + createPayment(t, srv, "evt-poor", 2_000_000) + "/capture"
	if status, body := call(srv, http.MethodPost, path, "", ""); status != http.StatusUnprocessableEntity {
		t.Fatalf("capture = %d %s, want 422", status, body)
	}
	wantEnqueued(t, srv, 0)

	_, _ = call(srv, http.MethodPost, "/v1/accounts/acct_evt/fund", "", `{"amount_cents":2000000}`)
	if status, body := call(srv, http.MethodPost, path, "", ""); status != http.StatusOK {
		t.Fatalf("capture after funding = %d %s, want 200", status, body)
	}
	wantEnqueued(t, srv, 1)
}

func TestGraphQLAndRESTCaptureShareOneEvent(t *testing.T) {
	srv := captureServer(t)
	id := createPayment(t, srv, "evt-graphql", 100)
	_, _ = call(srv, http.MethodPost, "/graphql", "", fmt.Sprintf(`{"query":"mutation { capture(id:\"%s\") { status } }"}`, id))
	wantEnqueued(t, srv, 1)
	_, _ = call(srv, http.MethodPost, "/v1/payment_intents/"+id+"/capture", "", "")
	wantEnqueued(t, srv, 1)
}

func TestConcurrentInvoiceCaptureQueuesOneEvent(t *testing.T) {
	srv := captureServer(t)
	_, body := call(srv, http.MethodPost, "/v1/rated_invoices", "evt-invoice",
		`{"account_id":"acct_evt","plan_id":"wholesale_100","period_start":"2026-11-01","period_end":"2026-11-30","usage_units":1500,"active_days":30}`)
	var invoice RatedInvoice
	if err := json.Unmarshal([]byte(body), &invoice); err != nil || invoice.ID == "" {
		t.Fatalf("create invoice: %s", body)
	}
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = call(srv, http.MethodPost, "/v1/rated_invoices/"+invoice.ID+"/capture", "", "")
		}()
	}
	wg.Wait()
	wantPostingCount(t, srv, "pi_1", 2)
	wantEnqueued(t, srv, 1)
}

// A hand-queued event must not stop a real capture from being announced.
func TestHandQueuedEventDoesNotReplaceCaptureEvent(t *testing.T) {
	srv := captureServer(t)
	id := createPayment(t, srv, "evt-squat", 100)
	_, _ = call(srv, http.MethodPost, "/v1/outbox/enqueue", "", fmt.Sprintf(`{"type":"payment.captured","id":"evt_%s"}`, id))
	_, _ = call(srv, http.MethodPost, "/v1/payment_intents/"+id+"/capture", "", "")
	wantEnqueued(t, srv, 2)
}

// Retrying create, or reading the intent, while the same payment is captured
// must not read the intent while Capture writes it. Fails only under -race.
func TestReadIntentWhileCapturing(t *testing.T) {
	srv := captureServer(t)
	for i := range 30 {
		key := fmt.Sprintf("evt-race-%d", i)
		id := createPayment(t, srv, key, 100)
		var wg sync.WaitGroup
		for _, read := range []func(){
			func() { call(srv, http.MethodPost, "/v1/payment_intents/"+id+"/capture", "", "") },
			func() {
				call(srv, http.MethodPost, "/v1/payment_intents", key, `{"account_id":"acct_evt","amount_cents":100,"currency":"USD"}`)
			},
			func() {
				call(srv, http.MethodPost, "/graphql", "", fmt.Sprintf(`{"query":"{ intent(id:\"%s\") { status } }"}`, id))
			},
		} {
			for range 4 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					read()
				}()
			}
		}
		wg.Wait()
	}
}
