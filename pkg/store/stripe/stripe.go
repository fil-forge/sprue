// Package stripe reads the stripes of each space: those being added, whose
// pieces are not all accepted yet, and the complete ones, with the storage
// node that holds each piece.
package stripe

import (
	"context"
	"time"

	stripecmds "github.com/fil-forge/libforge/commands/stripe"
	"github.com/fil-forge/ucantone/did"
	"github.com/fil-forge/ucantone/errors"
	"github.com/ipfs/go-cid"
	"github.com/multiformats/go-multihash"
)

const (
	PendingNotFoundErrorName = "PendingStripeNotFound"
	StripeNotFoundErrorName  = "StripeNotFound"
)

var (
	// ErrPendingNotFound indicates no pending stripe is stored for the task.
	ErrPendingNotFound = errors.New(PendingNotFoundErrorName, "pending stripe not found")
	// ErrStripeNotFound indicates the space holds no such stripe.
	ErrStripeNotFound = errors.New(StripeNotFoundErrorName, "stripe not found")
)

// Piece is one slot of a stripe and the storage node it is placed on.
type Piece struct {
	// Provider is the storage node allocated for the slot.
	Provider did.DID
	// Digest is the digest of the piece. In a pending stripe it is the digest
	// the slot's /http/put reported, and nil until that put is concluded.
	Digest multihash.Multihash
	// Allocation is the link of the /blob/allocate task that allocated the
	// slot of a pending stripe on Provider.
	Allocation cid.Cid
	// Failed is set in a pending stripe when the slot's /http/put was
	// concluded with a failure or with no usable digest.
	Failed bool
}

// Pending is a stripe being added: its pieces are allocated and not all of
// them are accepted.
type Pending struct {
	// Task is the link of the `/stripe/add` task that allocated the pieces.
	Task cid.Cid
	// Space the stripe is being added to.
	Space did.DID
	// Accept is the link of the /stripe/accept task the add promised.
	Accept cid.Cid
	// Scheme is the scheme and its parameters.
	Scheme stripecmds.Scheme
	// Size is the length in bytes of the data the stripe stores.
	Size uint64
	// Deadline is when the stripe is given up on if pieces are still missing.
	Deadline time.Time
	// Pieces holds each slot's piece, in slot order.
	Pieces []Piece
}

// Slot names one slot of a stripe that was allocated.
type Slot struct {
	// Task is the link of the `/stripe/add` task that allocated the stripe.
	Task cid.Cid
	// Slot is the slot's position in the stripe.
	Slot uint64
	// Settled says the stripe's outcome is decided, so the slot takes no
	// more puts.
	Settled bool
}

// Stripe is a complete stripe a space holds.
type Stripe struct {
	// Space that holds the stripe.
	Space did.DID
	// Stripe is S, the link of the stripe record.
	Stripe cid.Cid
	// Record is the DAG-CBOR encoded stripe record.
	Record []byte
	// Cause is the link of the `/stripe/add` task that stored the stripe.
	Cause cid.Cid
	// Pieces holds each slot's piece, in slot order.
	Pieces []Piece
	// InsertedAt is when the stripe was completed.
	InsertedAt time.Time
}

// Store reads the stripes of each space. The stripe tasks write them, each
// in its turn on a task queue, so nothing here does.
type Store interface {
	// GetPending returns the pending stripe of a `/stripe/add` task. May
	// return [ErrPendingNotFound].
	GetPending(ctx context.Context, task cid.Cid) (Pending, error)
	// Slots returns the stripe slot that each `/blob/allocate` task link
	// allocated, by that link. A link that allocated no slot is absent from
	// the result. A stripe's slots are known for as long as an upload
	// address of its allocations takes bytes.
	Slots(ctx context.Context, allocations []cid.Cid) (map[cid.Cid]Slot, error)
	// Get returns a stripe a space holds. May return [ErrStripeNotFound].
	Get(ctx context.Context, space did.DID, stripe cid.Cid) (Stripe, error)
	// HasPiece reports whether a stripe the space holds has a piece with the
	// digest, on any provider.
	HasPiece(ctx context.Context, space did.DID, digest multihash.Multihash) (bool, error)
	// HoldsPiece reports whether a stripe the space holds has a piece with
	// the digest on the provider.
	HoldsPiece(ctx context.Context, space did.DID, provider did.DID, digest multihash.Multihash) (bool, error)
}
