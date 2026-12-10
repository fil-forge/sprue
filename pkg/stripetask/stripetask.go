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
	"github.com/ipfs/go-cid"
	"go.uber.org/zap"
)

const (
	// ActionPut records what concluded /http/put tasks reported for the slots
	// of one pending stripe, and submits [ActionSettle] once every slot has a
	// report. It runs on [taskqueue.Stripe], so the puts of a stripe are
	// recorded one at a time and each sees the ones before it.
	ActionPut = "put"
	// ActionSettle ends a pending stripe whose puts are all concluded, or
	// whose deadline has passed: it accepts the pieces and stores the stripe,
	// or gives the stripe up, and issues the /stripe/accept receipt either
	// way. It runs on [taskqueue.Stripe].
	ActionSettle = "settle"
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
	// piece. It runs on [taskqueue.SpacePiece], only as the child of another
	// task, so the piece is never accepted while its claim is being
	// released, and waits behind a release that is being tried again.
	ActionAdd = "add"
	// ActionRelease asks a storage node to release a space's claim on a
	// piece of a stripe that was removed, unless something else in the space
	// still relies on the claim. It runs on [taskqueue.SpacePiece].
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

// settleWait is how long the conclusion of a stripe's last put waits for the
// stripe to be settled, to answer with its /stripe/accept receipt.
const settleWait = 30 * time.Second

// settleRetry is tried when a storage node or the agent store cannot be
// reached. A stripe still pending after the last attempt is settled again
// when one of its puts is concluded again, and given up on at its deadline.
var settleRetry = taskrunner.RetryPolicy{
	First:      time.Second,
	Max:        time.Minute,
	Multiplier: 2,
	Attempts:   8,
	Jitter:     0.2,
}

// ErrUnavailable is returned when the storage backend has no task queues.
var ErrUnavailable = errors.New("stripes need the postgres storage backend")

// PutRecorder records the concluded puts of a pending stripe.
type PutRecorder interface {
	// RecordPuts records what each put reported for its slot of the stripe
	// that the /stripe/add task add allocated. The first report for a slot
	// stands, and a stripe that is no longer pending records nothing.
	//
	// When the puts complete the stripe and it is settled in time, the
	// result is its /stripe/accept receipt with the invocations it names.
	// Otherwise the result is nil, and the receipt is stored under its task
	// once the stripe is settled.
	RecordPuts(ctx context.Context, add cid.Cid, puts []Put) (ucan.Container, error)
}

// Expirer gives up on the pending stripes that pass their deadline.
type Expirer interface {
	// ExpireAt arranges for the stripe that the /stripe/add task add is
	// about to allocate to be given up on if it is still pending at
	// deadline. It is called before the pending stripe is stored, so that no
	// pending stripe is without its deadline.
	ExpireAt(ctx context.Context, add cid.Cid, deadline time.Time) error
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
	_ Expirer     = (*Tasks)(nil)
	_ Remover     = (*Tasks)(nil)
)

// New registers the stripe tasks' handlers with runner, which must not have
// started. id signs the /stripe/accept receipts.
func New(runner *taskrunner.Runner, id identity.Identity, router *routing.Service, nodes piriclient.Provider, agentStore agent.Store, blobRegistry blobregistry.Store, replicaStore replica.Store, logger *zap.Logger) (*Tasks, error) {
	t := &Tasks{runner: runner, id: id, router: router, nodes: nodes, agent: agentStore, blobs: blobRegistry, replicas: replicaStore, log: logger.Named("stripe")}
	if err := runner.Handle(taskqueue.Stripe, ActionPut, recordPuts); err != nil {
		return nil, fmt.Errorf("registering %s.%s: %w", taskqueue.Stripe, ActionPut, err)
	}
	if err := runner.Handle(taskqueue.Stripe, ActionSettle, t.settle, taskrunner.WithRetry(settleRetry)); err != nil {
		return nil, fmt.Errorf("registering %s.%s: %w", taskqueue.Stripe, ActionSettle, err)
	}
	if err := runner.Handle(taskqueue.SpaceStripe, ActionHold, hold); err != nil {
		return nil, fmt.Errorf("registering %s.%s: %w", taskqueue.SpaceStripe, ActionHold, err)
	}
	if err := runner.Handle(taskqueue.SpaceStripe, ActionRemove, remove); err != nil {
		return nil, fmt.Errorf("registering %s.%s: %w", taskqueue.SpaceStripe, ActionRemove, err)
	}
	if err := runner.Handle(taskqueue.SpacePiece, ActionAdd, addPiece); err != nil {
		return nil, fmt.Errorf("registering %s.%s: %w", taskqueue.SpacePiece, ActionAdd, err)
	}
	if err := runner.Handle(taskqueue.SpacePiece, ActionRelease, t.release, taskrunner.WithRetry(releaseRetry)); err != nil {
		return nil, fmt.Errorf("registering %s.%s: %w", taskqueue.SpacePiece, ActionRelease, err)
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

func (t *Tasks) ExpireAt(ctx context.Context, add cid.Cid, deadline time.Time) error {
	var args bytes.Buffer
	if err := (&SettleArgs{Expire: true}).MarshalCBOR(&args); err != nil {
		return fmt.Errorf("encoding settle arguments: %w", err)
	}
	_, err := t.runner.Submit(ctx, taskrunner.Spec{
		Queue:     taskqueue.Stripe,
		Subject:   taskqueue.StripeSubject(add),
		Action:    ActionSettle,
		Args:      args.Bytes(),
		NotBefore: &deadline,
	})
	if err != nil {
		return fmt.Errorf("submitting the stripe's deadline: %w", err)
	}
	return nil
}

func (t *Tasks) RecordPuts(ctx context.Context, add cid.Cid, puts []Put) (ucan.Container, error) {
	var args bytes.Buffer
	if err := (&PutArgs{Puts: puts}).MarshalCBOR(&args); err != nil {
		return nil, fmt.Errorf("encoding puts: %w", err)
	}
	settle, err := t.runner.Run(ctx, taskrunner.Spec{
		Queue:   taskqueue.Stripe,
		Subject: taskqueue.StripeSubject(add),
		Action:  ActionPut,
		Args:    args.Bytes(),
	})
	if err != nil {
		return nil, fmt.Errorf("recording stripe puts: %w", err)
	}
	if len(settle) != len(taskrunner.TaskID{}) {
		return nil, nil
	}

	// The puts are recorded whatever becomes of the wait: a stripe not
	// settled in time is settled all the same, and its receipt is read by
	// its task afterwards.
	log := t.log.With(zap.Stringer("cause", add))
	waitCtx, cancel := context.WithTimeout(ctx, settleWait)
	defer cancel()
	outcome, err := t.runner.Wait(waitCtx, taskqueue.Stripe, taskrunner.TaskID(settle))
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
// /stripe/add task link, and its result is the ID of the [ActionSettle] task
// it submitted, if it did.
func recordPuts(ctx context.Context, ex *taskrunner.Exec, task taskrunner.Task) ([]byte, error) {
	var args PutArgs
	if err := args.UnmarshalCBOR(bytes.NewReader(task.Args)); err != nil {
		return nil, fmt.Errorf("decoding puts: %w", err)
	}

	rows, err := ex.DB().Query(ctx, `
		SELECT slot, digest IS NOT NULL OR failed FROM stripe_pending_piece WHERE task = $1
	`, task.Subject)
	if err != nil {
		return nil, fmt.Errorf("reading pending stripe: %w", err)
	}
	defer rows.Close()
	// reported says whether each slot already has a report.
	reported := map[uint64]bool{}
	for rows.Next() {
		var slot int64
		var has bool
		if err := rows.Scan(&slot, &has); err != nil {
			return nil, fmt.Errorf("reading pending stripe: %w", err)
		}
		reported[uint64(slot)] = has
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading pending stripe: %w", err)
	}
	// A stripe that was accepted or given up on has no slots left to fill.
	if len(reported) == 0 {
		return nil, nil
	}

	for _, put := range args.Puts {
		has, ok := reported[put.Slot]
		if !ok {
			return nil, fmt.Errorf("stripe has no slot %d", put.Slot)
		}
		// The first report for a slot stands, in the table and in this task.
		if has {
			continue
		}
		reported[put.Slot] = true
		if put.Digest == nil {
			err = ex.Write(ctx, `
				UPDATE stripe_pending_piece SET failed = TRUE
				WHERE task = $1 AND slot = $2 AND digest IS NULL AND NOT failed
			`, task.Subject, int64(put.Slot))
		} else {
			err = ex.Write(ctx, `
				UPDATE stripe_pending_piece SET digest = $3, put = $4
				WHERE task = $1 AND slot = $2 AND digest IS NULL AND NOT failed
			`, task.Subject, int64(put.Slot), digestutil.Format(put.Digest), put.Receipt)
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
	var settleArgs bytes.Buffer
	if err := (&SettleArgs{}).MarshalCBOR(&settleArgs); err != nil {
		return nil, fmt.Errorf("encoding settle arguments: %w", err)
	}
	settle, err := ex.Submit(ctx, taskrunner.Spec{Queue: taskqueue.Stripe, Subject: task.Subject, Action: ActionSettle, Args: settleArgs.Bytes()})
	if err != nil {
		return nil, fmt.Errorf("submitting %s: %w", ActionSettle, err)
	}
	return settle[:], nil
}

// Unavailable stands in for the stripe tasks on a storage backend without
// task queues.
type Unavailable struct{}

func (Unavailable) ExpireAt(context.Context, cid.Cid, time.Time) error { return ErrUnavailable }

// Remove does nothing: a backend that cannot store a stripe holds none.
func (Unavailable) Remove(context.Context, did.DID, cid.Cid, ucan.Invocation, []ucan.Delegation) error {
	return nil
}

func (Unavailable) RecordPuts(context.Context, cid.Cid, []Put) (ucan.Container, error) {
	return nil, ErrUnavailable
}
