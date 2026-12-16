package main

import (
	"fmt"
	"sync"
	"testing"
)

// capturePostings drops the funding entries written by Fund, leaving only the
// postings that captures produced.
func capturePostings(postings []Posting) []Posting {
	var out []Posting
	for _, p := range postings {
		if p.IntentID != "" {
			out = append(out, p)
		}
	}
	return out
}

// sumPostings adds up the journal entries for one account.
func sumPostings(postings []Posting, accountID string) int64 {
	var total int64
	for _, p := range postings {
		if p.AccountID == accountID {
			total += p.AmountCents
		}
	}
	return total
}

// TestBalanceEqualsSumOfPostings proves balances are derived from the journal,
// including money that entered the ledger through Fund.
func TestBalanceEqualsSumOfPostings(t *testing.T) {
	s := NewStore()
	if err := s.Fund("customer_a", 1000); err != nil {
		t.Fatal(err)
	}
	intent, _, err := s.CreateIntent("inv-1", "customer_a", 400, "USD")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Capture(intent.ID); err != nil {
		t.Fatal(err)
	}

	postings := s.Postings()
	for _, acct := range []string{"customer_a", settlementAccount, fundingAccount} {
		if got, want := s.Balance(acct), sumPostings(postings, acct); got != want {
			t.Fatalf("Balance(%s) = %d, but its postings sum to %d", acct, got, want)
		}
	}
	if got := s.Balance("customer_a"); got != 600 {
		t.Fatalf("customer balance = %d, want 600", got)
	}
}

// TestDebitsEqualCredits checks that the whole journal, and every posting
// group in it, sums to zero after funding, captures and a failed capture.
func TestDebitsEqualCredits(t *testing.T) {
	s := NewStore()
	_ = s.Fund("customer_a", 1000)
	_ = s.Fund("customer_b", 50)
	for i, acct := range []string{"customer_a", "customer_b"} {
		intent, _, err := s.CreateIntent(fmt.Sprintf("dc-%d", i), acct, 300, "EUR")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = s.Capture(intent.ID) // customer_b's capture fails for lack of funds
	}

	var debits, credits int64
	for _, p := range s.Postings() {
		if p.AmountCents < 0 {
			debits -= p.AmountCents
		} else {
			credits += p.AmountCents
		}
	}
	if debits != credits {
		t.Fatalf("debits %d != credits %d", debits, credits)
	}
	if err := s.CheckInvariants(); err != nil {
		t.Fatalf("CheckInvariants: %v", err)
	}
}

// TestCheckInvariantsDetectsUnbalancedJournal makes sure the check is not vacuous.
func TestCheckInvariantsDetectsUnbalancedJournal(t *testing.T) {
	s := NewStore()
	_ = s.Fund("customer_a", 100)
	s.mu.Lock()
	s.postings = append(s.postings, Posting{AccountID: "customer_a", AmountCents: 1, SettlementID: "rogue"})
	s.mu.Unlock()
	if err := s.CheckInvariants(); err == nil {
		t.Fatal("expected an unbalanced journal to fail CheckInvariants")
	}
	if err := s.postLocked(Posting{AccountID: "x", AmountCents: 5}, Posting{AccountID: "y", AmountCents: -4}); err == nil {
		t.Fatal("expected postLocked to refuse an unbalanced group")
	}
}

// TestConcurrentFundAndCaptureKeepInvariants runs funding and captures in
// parallel and checks the journal stays balanced.
func TestConcurrentFundAndCaptureKeepInvariants(t *testing.T) {
	s := NewStore()
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_ = s.Fund("customer_c", 100)
			intent, _, err := s.CreateIntent(fmt.Sprintf("cc-%d", i), "customer_c", 50, "USD")
			if err == nil {
				_, _ = s.Capture(intent.ID)
			}
		}(i)
	}
	wg.Wait()
	if err := s.CheckInvariants(); err != nil {
		t.Fatal(err)
	}
	if got := s.Balance("customer_c") + s.Balance(settlementAccount); got != 2000 {
		t.Fatalf("customer+settlement = %d, want 2000 funded", got)
	}
	if got, want := s.Balance("customer_c"), sumPostings(s.Postings(), "customer_c"); got != want {
		t.Fatalf("balance %d != postings sum %d", got, want)
	}
}
