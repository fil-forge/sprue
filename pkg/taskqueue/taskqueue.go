// Package taskqueue names the upload service's durable task queues, which run
// on the libforge task runner in Postgres.
package taskqueue

import (
	"github.com/fil-forge/libforge/digestutil"
	"github.com/fil-forge/libforge/taskrunner"
	"github.com/fil-forge/ucantone/did"
	"github.com/ipfs/go-cid"
	"github.com/multiformats/go-multihash"
)

// Stripe is the queue of work on one stripe that is not yet complete. Its
// subject is [StripeSubject], the stripe's /stripe/add task, since a stripe
// has no link until every piece has a digest.
const Stripe = "queue-stripe"

// stripeWorkers is how many pending stripes' async tasks one instance runs
// at once.
const stripeWorkers = 4

// StripeSubject is the subject on [Stripe] of the stripe that the /stripe/add
// task add allocated.
func StripeSubject(add cid.Cid) string {
	return add.String()
}

// SpaceStripe is the queue of work on one stripe in one space. Its subject is
// [SpaceStripeSubject], so everything done for a stripe in a space runs one
// at a time, on whichever instance takes it.
const SpaceStripe = "queue-space-stripe"

// spaceStripeWorkers is how many stripes' tasks one instance runs at once.
// Each is a round trip to every storage node that holds a piece.
const spaceStripeWorkers = 8

// SpaceStripeSubject is the subject of a stripe in a space on [SpaceStripe].
func SpaceStripeSubject(space did.DID, stripe cid.Cid) string {
	return space.String() + "/" + stripe.String()
}

// SpaceNodePiece is the queue of work on one piece on one storage node for one
// space: what a node keeps a claim for. Its subject is [SpaceNodePieceSubject],
// so the release of a claim never overlaps anything else done with it.
const SpaceNodePiece = "queue-space-node-piece"

// spaceNodePieceWorkers is how many claims' tasks one instance runs at once.
// Each is a round trip to one storage node.
const spaceNodePieceWorkers = 16

// SpaceNodePieceSubject is the subject on [SpaceNodePiece] of the piece with digest
// that provider holds for space.
func SpaceNodePieceSubject(space, provider did.DID, digest multihash.Multihash) string {
	return space.String() + "/" + provider.String() + "/" + digestutil.Format(digest)
}

// Queues lists the queues in order: a task may run sync children only on the
// queues after its own.
func Queues() []taskrunner.QueueOptions {
	return []taskrunner.QueueOptions{
		{Name: Stripe, Workers: stripeWorkers},
		{Name: SpaceStripe, Workers: spaceStripeWorkers},
		{Name: SpaceNodePiece, Workers: spaceNodePieceWorkers},
	}
}
