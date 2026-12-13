package authbroker

import (
	"errors"
	"sync"
	"time"

	"boba/internal/authproto"
)

var (
	errConflict = errors.New("transaction unavailable")
	errCapacity = errors.New("transaction capacity reached")
)

type phase uint8

const (
	created phase = iota
	issuerPending
	callbackPending
	ticketReady
	redeemed
	cancelled
)

type transaction struct {
	authproto.Create
	ID, Launch, State                 string
	Expires                           time.Time
	Phase                             phase
	BrowserHash, CodeHash, TicketHash string
	TicketExpires                     time.Time
	Denied                            bool
	AuthorizationFailed               bool
	CodeBox                           []byte
	Challenges                        int
	RedeemNonce, CancelNonce          authproto.Nonce
}

type selector struct{ id, launch, state string }

// transactionStore commits a bounded mutation only if its callback succeeds.
// The selector and expiry checks are part of the same atomic operation.
type transactionStore interface {
	insert(time.Time, transaction) error
	update(func() time.Time, selector, func(*transaction) error) error
}

type memoryStore struct {
	mu    sync.Mutex
	items map[string]transaction
}

const maxTransactions = 256

func (s *memoryStore) insert(now time.Time, tx transaction) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expire(now)
	if len(s.items) >= maxTransactions {
		return errCapacity
	}
	if _, exists := s.items[tx.ID]; exists {
		return errConflict
	}
	s.items[tx.ID] = tx
	return nil
}

func (s *memoryStore) update(now func() time.Time, match selector, change func(*transaction) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expire(now())
	if match.id != "" {
		tx, ok := s.items[match.id]
		if !ok {
			return errConflict
		}
		return s.apply(tx, change)
	}
	for _, tx := range s.items {
		if authproto.Match(match.launch, tx.Launch) || authproto.Match(match.state, tx.State) {
			return s.apply(tx, change)
		}
	}
	return errConflict
}

func (s *memoryStore) apply(tx transaction, change func(*transaction) error) error {
	if err := change(&tx); err != nil {
		return err
	}
	s.items[tx.ID] = tx
	return nil
}

func (s *memoryStore) expire(now time.Time) {
	for id, tx := range s.items {
		if !now.Before(tx.Expires) {
			delete(s.items, id)
		}
	}
}

func (t *transaction) finish(done phase) {
	t.Phase = done
	t.StartHash, t.RedeemHash, t.BrowserHash, t.CodeHash, t.TicketHash = "", "", "", "", ""
	t.RedeemNonce, t.CancelNonce = authproto.Nonce{}, authproto.Nonce{}
	t.CodeBox = nil
}
