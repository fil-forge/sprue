//go:build !codegen

package stripetask

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"time"

	blobcmds "github.com/fil-forge/libforge/commands/blob"
	stripecmds "github.com/fil-forge/libforge/commands/stripe"
	"github.com/fil-forge/libforge/taskrunner"
	"github.com/fil-forge/sprue/pkg/httpput"
	"github.com/fil-forge/sprue/pkg/routing"
	"github.com/fil-forge/sprue/pkg/taskqueue"
	"github.com/fil-forge/ucantone/did"
	ucanerrors "github.com/fil-forge/ucantone/errors"
	"github.com/fil-forge/ucantone/ucan"
	"github.com/fil-forge/ucantone/ucan/container"
	"github.com/fil-forge/ucantone/ucan/invocation"
	"github.com/fil-forge/ucantone/ucan/promise"
	"github.com/ipfs/go-cid"
	"go.uber.org/zap"
)

const (
	// AcceptGrace is how long past the expiry of its last allocation a
	// pending stripe is kept, for accepts in flight.
	AcceptGrace = 5 * time.Minute
	// allocateWait is the longest a /stripe/add waits for its turn.
	allocateWait = time.Minute
	// cancelTimeout is how long cancelling an abandoned add may take.
	cancelTimeout = 5 * time.Second
	// MaxAddValidity is the longest a /stripe/add may be valid for, counted
	// from when it is received. The invocation can be delivered again until
	// it expires, and a settled stripe is kept that long to answer it, so
	// this bounds how long a stripe's rows wait on its add.
	MaxAddValidity = time.Hour
	// AddValiditySkew is how far ahead of this service's clock an issuer's
	// may run.
	AddValiditySkew = time.Minute
)

// InvalidExpirationErrorName names the failure of a /stripe/add that does
// not expire, or that expires more than [MaxAddValidity] ahead.
const InvalidExpirationErrorName = "InvalidExpiration"

// CheckAddExpiry reports whether a /stripe/add that expires at exp, received
// at now, is valid for no longer than it may be. It returns a named failure
// when it is not.
func CheckAddExpiry(exp *ucan.UnixTimestamp, now time.Time) error {
	if exp == nil {
		return ucanerrors.New(InvalidExpirationErrorName, "a %s must expire", stripecmds.Add.Command)
	}
	if time.Unix(int64(*exp), 0).After(now.Add(MaxAddValidity + AddValiditySkew)) {
		return ucanerrors.New(InvalidExpirationErrorName, "a %s must expire within %s", stripecmds.Add.Command, MaxAddValidity)
	}
	return nil
}

// allocateFailures are the reasons a stripe cannot be allocated that a
// /stripe/add answers by name.
var allocateFailures = []struct {
	name string
	err  error
}{
	{routing.NoRoutingPolicyErrorName, routing.ErrNoRoutingPolicy},
	{routing.InsufficientFailureDomainsErrorName, routing.ErrInsufficientFailureDomains},
	{routing.CandidateUnavailableErrorName, routing.ErrCandidateUnavailable},
	{blobcmds.UnsupportedDigestCodeErrorName, blobcmds.ErrUnsupportedDigestCode},
}

// Allocation is what a /stripe/add is answered with.
type Allocation struct {
	// Accept is the /stripe/accept task that completes the stripe.
	Accept cid.Cid
	// Message carries the tasks issued for the stripe and the receipts of
	// its allocations. When an earlier delivery of the same /stripe/add
	// allocated the stripe, it also carries the receipts of the puts
	// concluded since, and the stripe's outcome once it is decided.
	Message ucan.Container
}

// Allocator allocates the pieces of a stripe.
type Allocator interface {
	// Allocate allocates each piece of the stripe that the /stripe/add task
	// add asks for on a storage node chosen by the placement rule, and
	// stores the stripe as pending with its deadline. A /stripe/add
	// delivered more than once is allocated once, for as long as the stripe
	// is pending and, once it is settled, until the invocation expires.
	//
	// A stripe that cannot be placed fails with the error that says why:
	// [routing.ErrNoRoutingPolicy], [routing.ErrInsufficientFailureDomains],
	// [routing.ErrCandidateUnavailable] or [blobcmds.ErrUnsupportedDigestCode].
	Allocate(ctx context.Context, add ucan.Invocation, proofs []ucan.Delegation, space did.DID, args *stripecmds.AddArguments) (Allocation, error)
}

func (t *Tasks) Allocate(ctx context.Context, inv ucan.Invocation, proofs []ucan.Delegation, space did.DID, args *stripecmds.AddArguments) (Allocation, error) {
	add := inv.Task().Link()
	var arguments bytes.Buffer
	if err := args.MarshalCBOR(&arguments); err != nil {
		return Allocation{}, fmt.Errorf("encoding stripe add arguments: %w", err)
	}
	// A node asked to release a piece of the stripe, should it fail, is
	// shown that the space asked for the stripe.
	cause, err := container.Encode(container.Raw, container.New(
		container.WithInvocations(inv),
		container.WithDelegations(proofs...),
	))
	if err != nil {
		return Allocation{}, fmt.Errorf("encoding the cause: %w", err)
	}
	var taskArgs bytes.Buffer
	if err := (&AllocateArgs{Space: space.String(), Arguments: arguments.Bytes(), Cause: cause}).MarshalCBOR(&taskArgs); err != nil {
		return Allocation{}, fmt.Errorf("encoding allocate arguments: %w", err)
	}
	// The add does not start once its caller's own deadline has passed.
	expires := time.Now().Add(allocateWait)
	if deadline, ok := ctx.Deadline(); ok && deadline.Before(expires) {
		expires = deadline
	}
	id, out, err := t.runner.RunTask(ctx, taskrunner.Spec{
		Queue:   taskqueue.Stripe,
		Subject: taskqueue.StripeSubject(add),
		Action:  ActionAllocate,
		Args:    taskArgs.Bytes(),
		Expires: &expires,
	})
	if err != nil {
		if ctx.Err() != nil {
			// The caller has gone and the task stays queued. An add that has
			// not started is cancelled, so no worker allocates pieces that
			// nobody will send. One that has started runs on.
			cancelCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cancelTimeout)
			defer cancel()
			if cerr := t.runner.Cancel(cancelCtx, taskqueue.Stripe, id); cerr != nil {
				t.log.Warn("failed to cancel a stripe add whose caller has gone",
					zap.Stringer("cause", add), zap.Error(cerr))
			}
		}
		return Allocation{}, fmt.Errorf("allocating stripe: %w", err)
	}
	var result AllocateResult
	if err := result.UnmarshalCBOR(bytes.NewReader(out)); err != nil {
		return Allocation{}, fmt.Errorf("decoding allocate result: %w", err)
	}
	if result.Failure != "" {
		for _, failure := range allocateFailures {
			if failure.name == result.Failure {
				return Allocation{}, failure.err
			}
		}
		return Allocation{}, fmt.Errorf("allocating stripe: %s", result.Failure)
	}
	alloc := Allocation{}
	if alloc.Accept, err = cid.Decode(result.Accept); err != nil {
		return Allocation{}, fmt.Errorf("parsing stripe accept link: %w", err)
	}
	if alloc.Message, err = container.Decode(result.Message); err != nil {
		return Allocation{}, fmt.Errorf("decoding allocate message: %w", err)
	}
	return alloc, nil
}

// allocate is the [ActionAllocate] handler. Its subject is the /stripe/add
// task link, so two deliveries of one /stripe/add take turns and the second
// finds the stripe the first allocated.
//
// The pending stripe and its deadline commit together when the task ends.
// The storage nodes are asked for their allocations before that, so a task
// that fails to commit leaves allocations no stripe names, which expire on
// their nodes.
func (t *Tasks) allocate(ctx context.Context, ex *taskrunner.Exec, task taskrunner.Task) ([]byte, error) {
	add, err := cid.Decode(task.Subject)
	if err != nil {
		return nil, fmt.Errorf("parsing subject: %w", err)
	}
	var args AllocateArgs
	if err := args.UnmarshalCBOR(bytes.NewReader(task.Args)); err != nil {
		return nil, fmt.Errorf("decoding allocate arguments: %w", err)
	}
	space, err := did.Parse(args.Space)
	if err != nil {
		return nil, fmt.Errorf("parsing space: %w", err)
	}
	var addArgs stripecmds.AddArguments
	if err := addArgs.UnmarshalCBOR(bytes.NewReader(args.Arguments)); err != nil {
		return nil, fmt.Errorf("decoding stripe add arguments: %w", err)
	}
	log := t.log.With(zap.Stringer("cause", add), zap.Stringer("space", space))

	// An earlier delivery of the same /stripe/add allocated the stripe.
	earlier, err := readPending(ctx, ex.DB(), task.Subject)
	if err != nil {
		return nil, err
	}
	if earlier != nil {
		log.Debug("stripe is already allocated")
		message, err := earlier.answer()
		if err != nil {
			return nil, taskrunner.Permanent(err)
		}
		return encodeAllocateResult(&AllocateResult{Accept: earlier.accept.String(), Message: message})
	}

	pieces, perDomain, err := Pieces(&addArgs)
	if err != nil {
		return nil, fmt.Errorf("laying out stripe: %w", err)
	}
	slots, err := allocateSlots(ctx, t.router, t.nodes, t.agent, space, pieces, perDomain, add, log)
	if err != nil {
		for _, failure := range allocateFailures {
			if errors.Is(err, failure.err) {
				return encodeAllocateResult(&AllocateResult{Failure: failure.name})
			}
		}
		return nil, fmt.Errorf("allocating stripe: %w", err)
	}
	// From here a failure leaves the allocations without a stripe.
	result, err := t.storePending(ctx, ex, task.Subject, add, args.Cause, space, &addArgs, pieces, slots)
	if err != nil {
		rejectSlots(ctx, t.nodes, t.agent, slots, log)
		return nil, err
	}
	return encodeAllocateResult(result)
}

// storePending issues the put of each slot and the /stripe/accept that
// completes the stripe, and writes the pending stripe and its deadline with
// the task.
func (t *Tasks) storePending(
	ctx context.Context,
	ex *taskrunner.Exec,
	subject string,
	add cid.Cid,
	cause []byte,
	space did.DID,
	args *stripecmds.AddArguments,
	pieces []blobcmds.BlobSpec,
	slots []allocatedSlot,
) (*AllocateResult, error) {
	var expires int64
	var issued, invs []ucan.Invocation
	var rcpts []ucan.Receipt
	accepts := make([]promise.AwaitOK, 0, len(slots))
	for i, slot := range slots {
		putInv, _, err := httpput.Invoke(pieces[i], add, slot.inv.Task().Link())
		if err != nil {
			return nil, fmt.Errorf("issuing the put of slot %d: %w", i, err)
		}
		// The task the slot's node is asked to accept the piece with, once
		// every put is concluded. It is fixed here so that the stripe's
		// accept can name it: a node records the task that made its claim.
		slotInv, err := blobcmds.Accept.Invoke(t.id, slot.provider.ID,
			&blobcmds.AcceptArguments{Space: space, Blob: pieces[i], Put: promise.AwaitOK{Task: putInv.Task().Link()}},
			invocation.WithAudience(slot.provider.ID), invocation.WithNoNonce())
		if err != nil {
			return nil, fmt.Errorf("issuing the accept of slot %d: %w", i, err)
		}
		issued = append(issued, putInv, slotInv)
		invs = append(invs, slot.inv, putInv, slotInv)
		rcpts = append(rcpts, slot.rcpt)
		accepts = append(accepts, promise.AwaitOK{Task: slotInv.Task().Link()})
		expires = max(expires, slot.ok.Address.Expires)
	}
	// The upload service runs this task itself, once every put is concluded.
	// The accepts make it unique to this add, so it needs no nonce.
	accInv, err := stripecmds.Accept.Invoke(t.id, t.id.DID(),
		&stripecmds.AcceptArguments{Space: space, Accept: accepts},
		invocation.WithAudience(t.id.DID()), invocation.WithNoNonce())
	if err != nil {
		return nil, fmt.Errorf("issuing stripe accept: %w", err)
	}
	issued = append(issued, accInv)
	invs = append(invs, accInv)
	// The conclusion of a put finds its invocation in the agent store by the
	// task its receipt names.
	if err := writeMessage(ctx, t.agent, issued, nil); err != nil {
		return nil, fmt.Errorf("recording the stripe's tasks: %w", err)
	}
	message, err := container.Encode(container.Raw, container.New(
		container.WithInvocations(invs...),
		container.WithReceipts(rcpts...),
	))
	if err != nil {
		return nil, fmt.Errorf("encoding the stripe's tasks: %w", err)
	}

	// The stripe is given up on once no allocation can still take its piece.
	deadline := time.Unix(expires, 0).Add(AcceptGrace)
	var scheme bytes.Buffer
	if err := args.Scheme.MarshalCBOR(&scheme); err != nil {
		return nil, fmt.Errorf("encoding scheme: %w", err)
	}
	if err := ex.Write(ctx, `
		INSERT INTO stripe_pending (task, space, accept, scheme, size, expires_at, cause, issued)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
	`, subject, space.String(), accInv.Task().Link().String(), scheme.Bytes(), int64(args.Size), deadline, cause, message); err != nil {
		return nil, fmt.Errorf("storing pending stripe: %w", err)
	}
	for i, slot := range slots {
		if err := ex.Write(ctx, `
			INSERT INTO stripe_pending_piece (task, slot, provider, allocation)
			VALUES ($1, $2, $3, $4)
		`, subject, i, slot.provider.ID.String(), slot.inv.Task().Link().String()); err != nil {
			return nil, fmt.Errorf("storing pending stripe piece: %w", err)
		}
	}
	var acceptArgs bytes.Buffer
	if err := (&AcceptArgs{Expire: true, Accept: accInv.Task().Link().String()}).MarshalCBOR(&acceptArgs); err != nil {
		return nil, fmt.Errorf("encoding accept arguments: %w", err)
	}
	if _, err := ex.Submit(ctx, taskrunner.Spec{
		Queue:     taskqueue.Stripe,
		Subject:   subject,
		Action:    ActionAccept,
		Args:      acceptArgs.Bytes(),
		NotBefore: &deadline,
	}); err != nil {
		return nil, fmt.Errorf("submitting the stripe's deadline: %w", err)
	}
	return &AllocateResult{Accept: accInv.Task().Link().String(), Message: message}, nil
}

func encodeAllocateResult(result *AllocateResult) ([]byte, error) {
	var out bytes.Buffer
	if err := result.MarshalCBOR(&out); err != nil {
		return nil, fmt.Errorf("encoding allocate result: %w", err)
	}
	return out.Bytes(), nil
}
