// Package stripe stores the stripes of each space: those being added, whose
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
	PendingExistsErrorName   = "PendingStripeExists"
	PendingNotFoundErrorName = "PendingStripeNotFound"
	SlotNotFoundErrorName    = "StripeSlotNotFound"
	PieceAcceptedErrorName   = "StripePieceAccepted"
	IncompleteErrorName      = "StripeIncomplete"
	StripeNotFoundErrorName  = "StripeNotFound"
)

var (
	// ErrPendingExists indicates a pending stripe is already stored for the task.
	ErrPendingExists = errors.New(PendingExistsErrorName, "pending stripe already exists")
	// ErrPendingNotFound indicates no pending stripe is stored for the task.
	ErrPendingNotFound = errors.New(PendingNotFoundErrorName, "pending stripe not found")
	// ErrSlotNotFound indicates the pending stripe has no such slot.
	ErrSlotNotFound = errors.New(SlotNotFoundErrorName, "stripe has no such slot")
	// ErrPieceAccepted indicates the slot's piece was already accepted with a
	// different digest.
	ErrPieceAccepted = errors.New(PieceAcceptedErrorName, "piece already accepted with a different digest")
	// ErrIncomplete indicates the pending stripe has pieces not yet accepted.
	ErrIncomplete = errors.New(IncompleteErrorName, "stripe has pieces that are not accepted")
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

// Complete reports whether every piece is accepted.
func (p Pending) Complete() bool {
	for _, piece := range p.Pieces {
		if piece.Digest == nil {
			return false
		}
	}
	return true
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

type Store interface {
	// AddPending stores a stripe being added. May return [ErrPendingExists].
	AddPending(ctx context.Context, pending Pending) error
	// GetPending returns the pending stripe of a `/stripe/add` task. May
	// return [ErrPendingNotFound].
	GetPending(ctx context.Context, task cid.Cid) (Pending, error)
	// AcceptPiece records the digest a slot's piece was accepted with, and
	// returns the pending stripe as it then stands. Accepting a slot again
	// with the same digest changes nothing. May return [ErrPendingNotFound],
	// [ErrSlotNotFound] or [ErrPieceAccepted].
	AcceptPiece(ctx context.Context, task cid.Cid, slot int, digest multihash.Multihash) (Pending, error)
	// RemovePending deletes a pending stripe and returns it as it stood. May
	// return [ErrPendingNotFound].
	RemovePending(ctx context.Context, task cid.Cid) (Pending, error)
	// Complete turns a pending stripe whose pieces are all accepted into a
	// stripe of its space, identified by the link of the given record, and
	// deletes the pending stripe. If the space already holds that stripe, the
	// stored stripe and its placement are kept as they are. It returns the
	// stripe the space holds, and whether this call stored it. May return
	// [ErrPendingNotFound] or [ErrIncomplete].
	Complete(ctx context.Context, task cid.Cid, stripe cid.Cid, record []byte) (Stripe, bool, error)
	// Get returns a stripe a space holds. May return [ErrStripeNotFound].
	Get(ctx context.Context, space did.DID, stripe cid.Cid) (Stripe, error)
	// HasPiece reports whether a stripe the space holds has a piece with the
	// digest, on any provider.
	HasPiece(ctx context.Context, space did.DID, digest multihash.Multihash) (bool, error)
	// HoldsPiece reports whether a stripe the space holds has a piece with
	// the digest on the provider.
	HoldsPiece(ctx context.Context, space did.DID, provider did.DID, digest multihash.Multihash) (bool, error)
	// Remove deletes a stripe from a space and returns it as it stood. May
	// return [ErrStripeNotFound].
	Remove(ctx context.Context, space did.DID, stripe cid.Cid) (Stripe, error)
}
