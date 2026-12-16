package main

import (
	"errors"
	"fmt"
	"regexp"
	"sync"
	"time"
)

var (
	ErrInvalid             = errors.New("invalid request")
	ErrNotFound            = errors.New("not found")
	ErrIdempotencyConflict = errors.New("idempotency key reused with a different payload")
	ErrInsufficientFunds   = errors.New("insufficient funds")
)

var currencyRE = regexp.MustCompile(`^[A-Z]{3}$`)

type PaymentIntent struct {
	ID             string    `json:"id"`
	AccountID      string    `json:"account_id"`
	AmountCents    int64     `json:"amount_cents"`
	Currency       string    `json:"currency"`
	Status         string    `json:"status"`
	IdempotencyKey string    `json:"-"`
	CreatedAt      time.Time `json:"created_at"`
}

type Posting struct {
	IntentID     string `json:"intent_id"`
	AccountID    string `json:"account_id"`
	AmountCents  int64  `json:"amount_cents"`
	Currency     string `json:"currency"`
	SettlementID string `json:"settlement_id"`
}

// Store is an in-memory double-entry ledger. The postings journal is the only
// source of truth: every money movement (funding and capture) is written as a
// balanced group of postings that sums to zero, and an account balance is the
// sum of that account's postings. There is no separately mutated balance.
type Store struct {
	mu       sync.Mutex
	intents  map[string]*PaymentIntent
	byKey    map[string]string
	postings []Posting
	fundings int
}

const (
	settlementAccount = "merchant_settlement"
	// fundingAccount is the contra account for dev/test top-ups made with Fund.
	// It goes negative by the total amount ever funded into the ledger.
	fundingAccount = "external_funding"
)

func NewStore() *Store {
	return &Store{
		intents: make(map[string]*PaymentIntent),
		byKey:   make(map[string]string),
	}
}

// postLocked appends one balanced group of postings. It refuses any group whose
// amounts do not sum to zero, so the journal can never become unbalanced.
// Caller must hold s.mu.
func (s *Store) postLocked(group ...Posting) error {
	var sum int64
	for _, p := range group {
		sum += p.AmountCents
	}
	if len(group) < 2 || sum != 0 {
		return fmt.Errorf("%w: unbalanced posting group (sum %d)", ErrInvalid, sum)
	}
	s.postings = append(s.postings, group...)
	return nil
}

// balanceLocked derives an account balance from the journal. Caller must hold s.mu.
func (s *Store) balanceLocked(accountID string) int64 {
	var total int64
	for _, p := range s.postings {
		if p.AccountID == accountID {
			total += p.AmountCents
		}
	}
	return total
}

func validate(accountID string, amount int64, currency string) error {
	if accountID == "" {
		return fmt.Errorf("%w: account_id is required", ErrInvalid)
	}
	if amount <= 0 {
		return fmt.Errorf("%w: amount_cents must be positive", ErrInvalid)
	}
	if !currencyRE.MatchString(currency) {
		return fmt.Errorf("%w: currency must be a 3-letter ISO code", ErrInvalid)
	}
	return nil
}

func (s *Store) Fund(accountID string, amount int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if accountID == "" || amount <= 0 {
		return fmt.Errorf("%w: account_id and positive amount_cents are required", ErrInvalid)
	}
	s.fundings++
	ref := fmt.Sprintf("fund_%d", s.fundings)
	return s.postLocked(
		Posting{AccountID: fundingAccount, AmountCents: -amount, SettlementID: ref},
		Posting{AccountID: accountID, AmountCents: amount, SettlementID: ref},
	)
}

// CreateIntent is idempotent by key: replaying the same key and payload returns
// the original intent; reusing the key with a different payload is a conflict.
func (s *Store) CreateIntent(key, accountID string, amount int64, currency string) (*PaymentIntent, bool, error) {
	if key == "" {
		return nil, false, fmt.Errorf("%w: Idempotency-Key header is required", ErrInvalid)
	}
	if err := validate(accountID, amount, currency); err != nil {
		return nil, false, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if existingID, ok := s.byKey[key]; ok {
		existing := s.intents[existingID]
		if existing.AccountID != accountID || existing.AmountCents != amount || existing.Currency != currency {
			return nil, false, ErrIdempotencyConflict
		}
		return existing, false, nil
	}

	intent := &PaymentIntent{
		ID:             fmt.Sprintf("pi_%d", len(s.intents)+1),
		AccountID:      accountID,
		AmountCents:    amount,
		Currency:       currency,
		Status:         "requires_capture",
		IdempotencyKey: key,
		CreatedAt:      time.Now().UTC(),
	}
	s.intents[intent.ID] = intent
	s.byKey[key] = intent.ID
	return intent, true, nil
}

// Capture posts a double-entry pair exactly once. Replaying capture on an
// already-captured intent is a no-op and returns the captured intent.
func (s *Store) Capture(id string) (*PaymentIntent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	intent, ok := s.intents[id]
	if !ok {
		return nil, ErrNotFound
	}
	if intent.Status == "captured" {
		return intent, nil
	}
	if s.balanceLocked(intent.AccountID) < intent.AmountCents {
		return nil, ErrInsufficientFunds
	}

	if err := s.postLocked(
		Posting{IntentID: intent.ID, AccountID: intent.AccountID, AmountCents: -intent.AmountCents, Currency: intent.Currency, SettlementID: "stl_" + intent.ID},
		Posting{IntentID: intent.ID, AccountID: settlementAccount, AmountCents: intent.AmountCents, Currency: intent.Currency, SettlementID: "stl_" + intent.ID},
	); err != nil {
		return nil, err
	}
	intent.Status = "captured"
	return intent, nil
}

// Balance returns the sum of the account's postings.
func (s *Store) Balance(accountID string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.balanceLocked(accountID)
}

// CheckInvariants verifies the double-entry rules over the whole journal: every
// posting group (same SettlementID) sums to zero, so total debits equal total
// credits.
func (s *Store) CheckInvariants() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	groups := make(map[string]int64)
	var total int64
	for _, p := range s.postings {
		groups[p.SettlementID] += p.AmountCents
		total += p.AmountCents
	}
	for id, sum := range groups {
		if sum != 0 {
			return fmt.Errorf("posting group %s sums to %d, want 0", id, sum)
		}
	}
	if total != 0 {
		return fmt.Errorf("journal sums to %d, want 0", total)
	}
	return nil
}

func (s *Store) Postings() []Posting {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Posting, len(s.postings))
	copy(out, s.postings)
	return out
}

func (s *Store) Intent(id string) (*PaymentIntent, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	intent, ok := s.intents[id]
	return intent, ok
}
