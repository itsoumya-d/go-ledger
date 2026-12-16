package main

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

// With no webhook secret configured, signature verification must fail closed:
// an unsigned or self-signed event must not be processed.
func TestWebhookRejectedWhenSecretUnset(t *testing.T) {
	svc := NewSubscriptionService("")
	payload := []byte(`{"id":"evt_unsigned","type":"invoice.payment_succeeded","data":{}}`)

	for _, sig := range []string{"", "anything", computeTestSignature("", payload)} {
		if err := svc.VerifySignature(payload, sig); !errors.Is(err, ErrInvalidSignature) {
			t.Fatalf("VerifySignature(sig=%q) with no secret = %v, want ErrInvalidSignature", sig, err)
		}
		if _, processed, err := svc.ProcessWebhookEvent(sig, payload); err == nil || processed {
			t.Fatalf("ProcessWebhookEvent(sig=%q) with no secret processed=%v err=%v, want rejection", sig, processed, err)
		}
	}
}

func TestWebhookHTTPRejectedWhenSecretUnset(t *testing.T) {
	t.Setenv("STRIPE_WEBHOOK_SECRET", "")
	srv := httptest.NewServer(newServer(NewStore()))
	defer srv.Close()

	body := []byte(`{"id":"evt_http_unsigned","type":"invoice.payment_succeeded","data":{}}`)
	resp, err := http.Post(srv.URL+"/v1/webhooks/stripe", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 when no webhook secret is configured", resp.StatusCode)
	}
}
