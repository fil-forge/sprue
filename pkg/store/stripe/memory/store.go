// Package memory provides an in-memory implementation of stripe.Store.
package memory

import (
	"bytes"
	"context"
	"slices"
	"sync"
	"time"

	"github.com/fil-forge/sprue/pkg/store/stripe"
	"github.com/fil-forge/ucantone/did"
	"github.com/ipfs/go-cid"
	"github.com/multiformats/go-multihash"
)

type stripeKey struct {
	space  did.DID
	stripe cid.Cid
}

type Store struct {
	mutex   sync.Mutex
	pending map[cid.Cid]stripe.Pending
	stripes map[stripeKey]stripe.Stripe
}

var _ stripe.Store = (*Store)(nil)

func New() *Store {
	return &Store{
		pending: map[cid.Cid]stripe.Pending{},
		stripes: map[stripeKey]stripe.Stripe{},
	}
}

func (s *Store) AddPending(ctx context.Context, pending stripe.Pending) error {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	if _, ok := s.pending[pending.Task]; ok {
		return stripe.ErrPendingExists
	}
	s.pending[pending.Task] = clonePending(pending)
	return nil
}

func (s *Store) GetPending(ctx context.Context, task cid.Cid) (stripe.Pending, error) {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	pending, ok := s.pending[task]
	if !ok {
		return stripe.Pending{}, stripe.ErrPendingNotFound
	}
	return clonePending(pending), nil
}

func (s *Store) AcceptPiece(ctx context.Context, task cid.Cid, slot int, digest multihash.Multihash) (stripe.Pending, error) {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	pending, ok := s.pending[task]
	if !ok {
		return stripe.Pending{}, stripe.ErrPendingNotFound
	}
	if slot < 0 || slot >= len(pending.Pieces) {
		return stripe.Pending{}, stripe.ErrSlotNotFound
	}
	if existing := pending.Pieces[slot].Digest; existing != nil && !bytes.Equal(existing, digest) {
		return stripe.Pending{}, stripe.ErrPieceAccepted
	}
	pending.Pieces[slot].Digest = slices.Clone(digest)
	return clonePending(pending), nil
}

func (s *Store) RemovePending(ctx context.Context, task cid.Cid) (stripe.Pending, error) {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	pending, ok := s.pending[task]
	if !ok {
		return stripe.Pending{}, stripe.ErrPendingNotFound
	}
	delete(s.pending, task)
	return pending, nil
}

func (s *Store) Complete(ctx context.Context, task cid.Cid, link cid.Cid, record []byte) (stripe.Stripe, bool, error) {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	pending, ok := s.pending[task]
	if !ok {
		return stripe.Stripe{}, false, stripe.ErrPendingNotFound
	}
	if !pending.Complete() {
		return stripe.Stripe{}, false, stripe.ErrIncomplete
	}
	delete(s.pending, task)

	key := stripeKey{space: pending.Space, stripe: link}
	if existing, ok := s.stripes[key]; ok {
		return clone(existing), false, nil
	}
	stored := stripe.Stripe{
		Space:      pending.Space,
		Stripe:     link,
		Record:     slices.Clone(record),
		Cause:      task,
		Pieces:     pending.Pieces,
		InsertedAt: time.Now(),
	}
	s.stripes[key] = stored
	return clone(stored), true, nil
}

func (s *Store) Get(ctx context.Context, space did.DID, link cid.Cid) (stripe.Stripe, error) {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	stored, ok := s.stripes[stripeKey{space: space, stripe: link}]
	if !ok {
		return stripe.Stripe{}, stripe.ErrStripeNotFound
	}
	return clone(stored), nil
}

func (s *Store) Remove(ctx context.Context, space did.DID, link cid.Cid) (stripe.Stripe, error) {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	key := stripeKey{space: space, stripe: link}
	stored, ok := s.stripes[key]
	if !ok {
		return stripe.Stripe{}, stripe.ErrStripeNotFound
	}
	delete(s.stripes, key)
	return stored, nil
}

// The store shares no memory with its callers: what it is given and what it
// returns are copies, digests and scheme parameters included.

func clone(s stripe.Stripe) stripe.Stripe {
	s.Record = slices.Clone(s.Record)
	s.Pieces = clonePieces(s.Pieces)
	return s
}

func clonePending(p stripe.Pending) stripe.Pending {
	if rs := p.Scheme.ReedSolomon; rs != nil {
		params := *rs
		p.Scheme.ReedSolomon = &params
	}
	if copies := p.Scheme.Copies; copies != nil {
		params := *copies
		p.Scheme.Copies = &params
	}
	p.Pieces = clonePieces(p.Pieces)
	return p
}

func clonePieces(pieces []stripe.Piece) []stripe.Piece {
	cloned := make([]stripe.Piece, len(pieces))
	for i, piece := range pieces {
		cloned[i] = stripe.Piece{Provider: piece.Provider, Allocation: piece.Allocation, Digest: slices.Clone(piece.Digest), Failed: piece.Failed}
	}
	return cloned
}

func (s *Store) HoldsPiece(ctx context.Context, space did.DID, provider did.DID, digest multihash.Multihash) (bool, error) {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	for key, stored := range s.stripes {
		if key.space != space {
			continue
		}
		for _, piece := range stored.Pieces {
			if piece.Provider == provider && bytes.Equal(piece.Digest, digest) {
				return true, nil
			}
		}
	}
	return false, nil
}

func (s *Store) HasPiece(ctx context.Context, space did.DID, digest multihash.Multihash) (bool, error) {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	for key, stored := range s.stripes {
		if key.space != space {
			continue
		}
		for _, piece := range stored.Pieces {
			if bytes.Equal(piece.Digest, digest) {
				return true, nil
			}
		}
	}
	return false, nil
}
