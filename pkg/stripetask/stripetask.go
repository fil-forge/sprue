//go:build !codegen

// Package stripetask holds the durable tasks that store a stripe, which run
// on the upload service's task queues.
package stripetask

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"time"

	httpcmds "github.com/fil-forge/libforge/commands/http"
	stripecmds "github.com/fil-forge/libforge/commands/stripe"
	"github.com/fil-forge/libforge/digestutil"
	"github.com/fil-forge/libforge/identity"
	"github.com/fil-forge/libforge/taskrunner"
	"github.com/fil-forge/sprue/pkg/piriclient"
	"github.com/fil-forge/sprue/pkg/routing"
	"github.com/fil-forge/sprue/pkg/store/agent"
	blobregistry "github.com/fil-forge/sprue/pkg/store/blob_registry"
	"github.com/fil-forge/sprue/pkg/store/replica"
	"github.com/fil-forge/sprue/pkg/taskqueue"
	"github.com/fil-forge/ucantone/did"
	"github.com/fil-forge/ucantone/ucan"
	"github.com/fil-forge/ucantone/ucan/container"
	"github.com/fil-forge/ucantone/ucan/invocation"
	"github.com/fil-forge/ucantone/ucan/receipt"
	"github.com/fil-forge/ucantone/validator"
	"github.com/ipfs/go-cid"
	"github.com/multiformats/go-multihash"
	"go.uber.org/zap"
)

const (
	// ActionAllocate allocates the pieces of the stripe a /stripe/add asks
	// for, and stores the stripe as pending with its deadline. It runs on
	// [taskqueue.Stripe], so a /stripe/add delivered twice is allocated once.
	ActionAllocate = "allocate"
	// ActionPut records what concluded /http/put tasks reported for the slots
	// of one pending stripe, and submits [ActionAccept] once every slot has a
	// report. It runs on [taskqueue.Stripe], so the puts of a stripe are
	// recorded one at a time and each sees the ones before it.
	ActionPut = "put"
	// ActionAccept runs the /stripe/accept of a pending stripe whose puts
	// are all concluded, or whose deadline has passed: it accepts the pieces
	// and stores the stripe, or gives the stripe up, and issues the receipt
	// either way. It runs on [taskqueue.Stripe].
	ActionAccept = "accept"
	// ActionForget deletes the record of a settled stripe once its
	// /stripe/add can no longer be delivered again. It runs on
	// [taskqueue.Stripe].
	ActionForget = "forget"
	// ActionHold takes a stripe's turn in its space for the task that runs
	// it, and reports whether the space holds the stripe. It runs on
	// [taskqueue.SpaceStripe], only as the child of another task.
	ActionHold = "hold"
	// ActionRemove removes a stripe from a space and queues the release of
	// its pieces. It runs on [taskqueue.SpaceStripe], so it never runs while
	// the same stripe is being accepted in the space.
	ActionRemove = "remove"
	// ActionAdd takes a piece's turn on its storage node in its space for
	// the task that runs it, which is about to have the node accept the
	// piece. It runs on [taskqueue.SpaceNodePiece], only as the child of another
	// task, so the piece is never accepted while its claim is being
	// released, and waits behind a release that is being tried again.
	ActionAdd = "add"
	// ActionRelease asks a storage node to release a space's claim on a
	// piece of a stripe that was removed, unless something else in the space
	// still relies on the claim. It runs on [taskqueue.SpaceNodePiece].
	ActionRelease = "release"
)

// releaseRetry is tried when a storage node cannot be reached. A node checks
// that the /stripe/remove invocation it is shown is still valid, and an
// invocation is valid for 30 seconds unless its issuer says otherwise, so
// later attempts would be refused. A retry holds the subject: a failed
// attempt may already have released the claim.
var releaseRetry = taskrunner.RetryPolicy{
	First:        time.Second,
	Max:          8 * time.Second,
	Multiplier:   2,
	Attempts:     6,
	HoldsSubject: true,
}

// acceptWait is how long the conclusion of a stripe's last put waits for the
// stripe to be settled, to answer with its /stripe/accept receipt.
const acceptWait = 30 * time.Second

// acceptRetry is tried when a storage node cannot be reached, or the agent
// store that the outcome is published to. A stripe still pending after the last attempt is settled again
// when one of its puts is concluded again, and given up on at its deadline.
var acceptRetry = taskrunner.RetryPolicy{
	First:      time.Second,
	Max:        time.Minute,
	Multiplier: 2,
	Attempts:   8,
	Jitter:     0.2,
}

// forgetRetry is tried when the settled stripe cannot be deleted, so that a
// passing fault does not leave its record behind for good.
var forgetRetry = taskrunner.RetryPolicy{
	First:      time.Minute,
	Max:        time.Hour,
	Multiplier: 2,
	Attempts:   12,
	Jitter:     0.2,
}

// ErrUnavailable is returned when the storage backend has no task queues.
var ErrUnavailable = errors.New("stripes need the postgres storage backend")

// PutRecorder records the concluded puts of a pending stripe.
type PutRecorder interface {
	// RecordPuts records what each put's receipt reports for its slot of the stripe
	// that the /stripe/add task named by add allocated. The first report for a slot
	// stands, and a stripe that is no longer pending records nothing. A
	// report is recorded only when its receipt is for the put issued for
	// the slot and is signed by that put's issuer.
	//
	// When the puts complete the stripe and it is settled in time, the
	// result is its /stripe/accept receipt with the invocations it names.
	// Otherwise the result is nil, and the receipt is stored under its task
	// once the stripe is settled.
	RecordPuts(ctx context.Context, add cid.Cid, puts []Put) (ucan.Container, error)
}

// Remover removes the stripes a space holds.
type Remover interface {
	// Remove removes a stripe from a space, and queues the release of each
	// piece's claim on its storage node. cause is the /stripe/remove
	// invocation, which the nodes are shown with proofs, the delegations
	// that prove it. Removing a stripe the space does not hold does nothing.
	Remove(ctx context.Context, space did.DID, stripe cid.Cid, cause ucan.Invocation, proofs []ucan.Delegation) error
}

// Tasks runs the stripe tasks on a task runner.
type Tasks struct {
	runner *taskrunner.Runner
	id     ucan.Issuer
	router *routing.Service
	nodes  piriclient.Provider
	agent  agent.Store
	// blobs and replicas say which nodes hold the space's plain blobs.
	blobs    blobregistry.Store
	replicas replica.Store
	log      *zap.Logger
}

var (
	_ PutRecorder = (*Tasks)(nil)
	_ Allocator   = (*Tasks)(nil)
	_ Remover     = (*Tasks)(nil)
)

// New registers the stripe tasks' handlers with runner, which must not have
// started. id signs the /stripe/accept receipts.
func New(runner *taskrunner.Runner, id identity.Identity, router *routing.Service, nodes piriclient.Provider, agentStore agent.Store, blobRegistry blobregistry.Store, replicaStore replica.Store, logger *zap.Logger) (*Tasks, error) {
	t := &Tasks{runner: runner, id: id, router: router, nodes: nodes, agent: agentStore, blobs: blobRegistry, replicas: replicaStore, log: logger.Named("stripe")}
	if err := runner.Handle(taskqueue.Stripe, ActionAllocate, t.allocate); err != nil {
		return nil, fmt.Errorf("registering %s.%s: %w", taskqueue.Stripe, ActionAllocate, err)
	}
	if err := runner.Handle(taskqueue.Stripe, ActionPut, t.recordPuts); err != nil {
		return nil, fmt.Errorf("registering %s.%s: %w", taskqueue.Stripe, ActionPut, err)
	}
	if err := runner.Handle(taskqueue.Stripe, ActionAccept, t.accept, taskrunner.WithRetry(acceptRetry)); err != nil {
		return nil, fmt.Errorf("registering %s.%s: %w", taskqueue.Stripe, ActionAccept, err)
	}
	if err := runner.Handle(taskqueue.Stripe, ActionForget, forget, taskrunner.WithRetry(forgetRetry)); err != nil {
		return nil, fmt.Errorf("registering %s.%s: %w", taskqueue.Stripe, ActionForget, err)
	}
	if err := runner.Handle(taskqueue.SpaceStripe, ActionHold, hold); err != nil {
		return nil, fmt.Errorf("registering %s.%s: %w", taskqueue.SpaceStripe, ActionHold, err)
	}
	if err := runner.Handle(taskqueue.SpaceStripe, ActionRemove, remove); err != nil {
		return nil, fmt.Errorf("registering %s.%s: %w", taskqueue.SpaceStripe, ActionRemove, err)
	}
	if err := runner.Handle(taskqueue.SpaceNodePiece, ActionAdd, addPiece); err != nil {
		return nil, fmt.Errorf("registering %s.%s: %w", taskqueue.SpaceNodePiece, ActionAdd, err)
	}
	if err := runner.Handle(taskqueue.SpaceNodePiece, ActionRelease, t.release, taskrunner.WithRetry(releaseRetry)); err != nil {
		return nil, fmt.Errorf("registering %s.%s: %w", taskqueue.SpaceNodePiece, ActionRelease, err)
	}
	return t, nil
}

func (t *Tasks) Remove(ctx context.Context, space did.DID, stripe cid.Cid, cause ucan.Invocation, proofs []ucan.Delegation) error {
	encoded, err := container.Encode(container.Raw, container.New(
		container.WithInvocations(cause),
		container.WithDelegations(proofs...),
	))
	if err != nil {
		return fmt.Errorf("encoding the cause: %w", err)
	}
	var args bytes.Buffer
	if err := (&RemoveArgs{Space: space.String(), Stripe: stripe.String(), Cause: encoded}).MarshalCBOR(&args); err != nil {
		return fmt.Errorf("encoding remove arguments: %w", err)
	}
	_, err = t.runner.Run(ctx, taskrunner.Spec{
		Queue:   taskqueue.SpaceStripe,
		Subject: taskqueue.SpaceStripeSubject(space, stripe),
		Action:  ActionRemove,
		Args:    args.Bytes(),
	})
	if err != nil {
		return fmt.Errorf("removing stripe: %w", err)
	}
	return nil
}

func (t *Tasks) RecordPuts(ctx context.Context, add cid.Cid, puts []Put) (ucan.Container, error) {
	var args bytes.Buffer
	if err := (&PutArgs{Puts: puts}).MarshalCBOR(&args); err != nil {
		return nil, fmt.Errorf("encoding puts: %w", err)
	}
	accept, err := t.runner.Run(ctx, taskrunner.Spec{
		Queue:   taskqueue.Stripe,
		Subject: taskqueue.StripeSubject(add),
		Action:  ActionPut,
		Args:    args.Bytes(),
	})
	if err != nil {
		return nil, fmt.Errorf("recording stripe puts: %w", err)
	}
	if len(accept) != len(taskrunner.TaskID{}) {
		return nil, nil
	}

	// The puts are recorded whatever becomes of the wait: a stripe not
	// settled in time is settled all the same, and its receipt is read by
	// its task afterwards.
	log := t.log.With(zap.Stringer("cause", add))
	waitCtx, cancel := context.WithTimeout(ctx, acceptWait)
	defer cancel()
	outcome, err := t.runner.Wait(waitCtx, taskqueue.Stripe, taskrunner.TaskID(accept))
	if err != nil {
		log.Warn("stripe was not settled while its last put was concluded", zap.Error(err))
		return nil, nil
	}
	if len(outcome) == 0 {
		return nil, nil
	}
	ct, err := container.Decode(outcome)
	if err != nil {
		log.Error("failed to decode the outcome of a stripe", zap.Error(err))
		return nil, nil
	}
	return ct, nil
}

// recordPuts is the [ActionPut] handler. Its subject is the stripe's
// /stripe/add task link, and its result is the ID of the [ActionAccept] task
// it submitted, if it did.
func (t *Tasks) recordPuts(ctx context.Context, ex *taskrunner.Exec, task taskrunner.Task) ([]byte, error) {
	var args PutArgs
	if err := args.UnmarshalCBOR(bytes.NewReader(task.Args)); err != nil {
		return nil, fmt.Errorf("decoding puts: %w", err)
	}
	pending, err := readPending(ctx, ex.DB(), task.Subject)
	if err != nil {
		return nil, err
	}
	// A stripe that is settled has no slots left to fill.
	if pending == nil || pending.settled {
		return nil, nil
	}
	issued, err := pending.tasks()
	if err != nil {
		return nil, taskrunner.Permanent(fmt.Errorf("reading the stripe's tasks: %w", err))
	}
	log := t.log.With(zap.String("cause", task.Subject))
	// reported says whether each slot already has a report.
	reported := make([]bool, len(pending.pieces))
	for slot, piece := range pending.pieces {
		reported[slot] = piece.digest != nil || piece.failed
	}

	for _, put := range args.Puts {
		if put.Slot >= uint64(len(reported)) {
			return nil, fmt.Errorf("stripe has no slot %d", put.Slot)
		}
		// The first report for a slot stands, in the table and in this task.
		if reported[put.Slot] {
			continue
		}
		// A report that is not for the put issued for the slot leaves the
		// slot open.
		slot := issued.slots[put.Slot]
		rcpt, err := verifyPut(ctx, slot.put, put.Receipt)
		if err != nil {
			log.Warn("dropping an unverified report of a stripe put", zap.Uint64("slot", put.Slot), zap.Error(err))
			continue
		}
		reported[put.Slot] = true
		// A put that failed, or that reports no digest of the stripe's hash
		// function, fails its slot, so the stripe can be given up on.
		var digest multihash.Multihash
		if rcpt.Out().IsErr() {
			log.Warn("put of a stripe piece failed", zap.Uint64("slot", put.Slot))
		} else if digest, err = putDigest(rcpt, slot.blob.DigestCode()); err != nil {
			log.Warn("put of a stripe piece reports no usable digest", zap.Uint64("slot", put.Slot), zap.Error(err))
		}
		if digest == nil {
			err = ex.Write(ctx, `
				UPDATE stripe_pending_piece SET failed = TRUE, put = $3
				WHERE task = $1 AND slot = $2 AND digest IS NULL AND NOT failed
			`, task.Subject, int64(put.Slot), put.Receipt)
		} else {
			err = ex.Write(ctx, `
				UPDATE stripe_pending_piece SET digest = $3, put = $4
				WHERE task = $1 AND slot = $2 AND digest IS NULL AND NOT failed
			`, task.Subject, int64(put.Slot), digestutil.Format(digest), put.Receipt)
		}
		if err != nil {
			return nil, fmt.Errorf("recording put of slot %d: %w", put.Slot, err)
		}
	}

	for _, has := range reported {
		if !has {
			return nil, nil
		}
	}
	// Every put is concluded. Settling is submitted each time a conclusion
	// finds the stripe so, which is how a client has a stripe settled again
	// after its attempts ran out.
	var acceptArgs bytes.Buffer
	if err := (&AcceptArgs{Accept: pending.accept.String()}).MarshalCBOR(&acceptArgs); err != nil {
		return nil, fmt.Errorf("encoding accept arguments: %w", err)
	}
	accept, err := ex.Submit(ctx, taskrunner.Spec{Queue: taskqueue.Stripe, Subject: task.Subject, Action: ActionAccept, Args: acceptArgs.Bytes()})
	if err != nil {
		return nil, fmt.Errorf("submitting %s: %w", ActionAccept, err)
	}
	return accept[:], nil
}

// verifyPut checks that encoded is a receipt of put, signed by its issuer,
// and returns it.
func verifyPut(ctx context.Context, put ucan.Invocation, encoded []byte) (ucan.Receipt, error) {
	rcpt, err := receipt.Decode(encoded)
	if err != nil {
		return nil, fmt.Errorf("decoding receipt: %w", err)
	}
	if rcpt.Ran() != put.Task().Link() {
		return nil, fmt.Errorf("receipt is for task %s, the slot's put is %s", rcpt.Ran(), put.Task().Link())
	}
	if rcpt.Issuer() != put.Issuer() {
		return nil, fmt.Errorf("receipt is issued by %s, the put by %s", rcpt.Issuer(), put.Issuer())
	}
	// A receipt is an /ucan/assert/receipt invocation on the wire; verify its
	// signature as one.
	rcptInv, err := invocation.Decode(encoded)
	if err != nil {
		return nil, fmt.Errorf("decoding receipt: %w", err)
	}
	if err := validator.ValidateToken(ctx, rcptInv); err != nil {
		return nil, fmt.Errorf("verifying receipt: %w", err)
	}
	return rcpt, nil
}

// putDigest returns the digest a put receipt reports, checking it is a digest
// of the hash function code.
func putDigest(rcpt ucan.Receipt, code uint64) (multihash.Multihash, error) {
	out, _ := rcpt.Out().Unpack()
	var putOK httpcmds.PutOK
	if err := putOK.UnmarshalCBOR(bytes.NewReader(out)); err != nil {
		return nil, fmt.Errorf("decoding put result: %w", err)
	}
	if putOK.Blob == nil {
		return nil, errors.New("put result reports no digest")
	}
	decoded, err := multihash.Decode(putOK.Blob.Digest)
	if err != nil {
		return nil, fmt.Errorf("decoding reported digest: %w", err)
	}
	if decoded.Code != code {
		return nil, fmt.Errorf("reported digest has code 0x%x, the stripe names 0x%x", decoded.Code, code)
	}
	return putOK.Blob.Digest, nil
}

// Unavailable stands in for the stripe tasks on a storage backend without
// task queues.
type Unavailable struct{}

func (Unavailable) Allocate(context.Context, ucan.Invocation, []ucan.Delegation, did.DID, *stripecmds.AddArguments) (Allocation, error) {
	return Allocation{}, ErrUnavailable
}

// Remove does nothing: a backend that cannot store a stripe holds none.
func (Unavailable) Remove(context.Context, did.DID, cid.Cid, ucan.Invocation, []ucan.Delegation) error {
	return nil
}

func (Unavailable) RecordPuts(context.Context, cid.Cid, []Put) (ucan.Container, error) {
	return nil, ErrUnavailable
}
