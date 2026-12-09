// Package memory is the stripe store of the memory storage backend, which
// holds no stripes: storing one needs the task queues of the Postgres backend.
package memory

import (
	"context"

	"github.com/fil-forge/sprue/pkg/store/stripe"
	"github.com/fil-forge/ucantone/did"
	"github.com/ipfs/go-cid"
	"github.com/multiformats/go-multihash"
)

// Store is a stripe store with nothing in it.
type Store struct{}

var _ stripe.Store = (*Store)(nil)

func New() *Store {
	return &Store{}
}

func (*Store) GetPending(context.Context, cid.Cid) (stripe.Pending, error) {
	return stripe.Pending{}, stripe.ErrPendingNotFound
}

func (*Store) PendingSlots(context.Context, []cid.Cid) (map[cid.Cid]stripe.Slot, error) {
	return nil, nil
}

func (*Store) Get(context.Context, did.DID, cid.Cid) (stripe.Stripe, error) {
	return stripe.Stripe{}, stripe.ErrStripeNotFound
}

func (*Store) HasPiece(context.Context, did.DID, multihash.Multihash) (bool, error) {
	return false, nil
}

func (*Store) HoldsPiece(context.Context, did.DID, did.DID, multihash.Multihash) (bool, error) {
	return false, nil
}
