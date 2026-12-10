// Package taskqueue names the upload service's durable task queues, which run
// on the libforge task runner in Postgres.
package taskqueue

import (
	"github.com/fil-forge/libforge/taskrunner"
	"github.com/fil-forge/ucantone/did"
	"github.com/ipfs/go-cid"
)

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

// Queues lists the queues in order: a task may run sync children only on the
// queues after its own.
func Queues() []taskrunner.QueueOptions {
	return []taskrunner.QueueOptions{
		{Name: SpaceStripe, Workers: spaceStripeWorkers},
	}
}
