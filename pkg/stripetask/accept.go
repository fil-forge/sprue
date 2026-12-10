//go:build !codegen

package stripetask

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	assertcmds "github.com/fil-forge/libforge/commands/assert"
	blobcmds "github.com/fil-forge/libforge/commands/blob"
	httpcmds "github.com/fil-forge/libforge/commands/http"
	stripecmds "github.com/fil-forge/libforge/commands/stripe"
	"github.com/fil-forge/libforge/digestutil"
	"github.com/fil-forge/libforge/taskrunner"
	ucanlib "github.com/fil-forge/libforge/ucan"
	"github.com/fil-forge/sprue/pkg/piriclient"
	"github.com/fil-forge/sprue/pkg/store/agent"
	"github.com/fil-forge/sprue/pkg/taskqueue"
	"github.com/fil-forge/ucantone/did"
	edm "github.com/fil-forge/ucantone/errors/datamodel"
	"github.com/fil-forge/ucantone/ucan"
	"github.com/fil-forge/ucantone/ucan/container"
	"github.com/fil-forge/ucantone/ucan/invocation"
	"github.com/fil-forge/ucantone/ucan/receipt"
	"github.com/ipfs/go-cid"
	"github.com/jackc/pgx/v5"
	"github.com/multiformats/go-multihash"
	"go.uber.org/zap"
)

// nodeTimeout is how long the storage nodes of a stripe have to answer one
// round of requests.
const nodeTimeout = 30 * time.Second

// pendingStripe is a pending stripe as its rows stood when the task read
// them.
type pendingStripe struct {
	space did.DID
	// accept is the /stripe/accept task the stripe's receipt is issued for.
	accept cid.Cid
	scheme stripecmds.Scheme
	size   uint64
	// outcome is the encoded outcome, once it is decided.
	outcome []byte
	// accepting says a storage node may have accepted a piece of the stripe.
	accepting bool
	// cause is the /stripe/add the stripe was allocated for and the
	// delegations that prove it, as an encoded container.
	cause []byte
	// issued is the tasks issued for the stripe and the receipts of its
	// allocations, as an encoded container.
	issued []byte
	// settled says the outcome is published.
	settled bool
	// expires is when the last upload address of the stripe's allocations
	// stops taking bytes, with a grace period.
	expires time.Time
	pieces  []pendingPiece
}

// pendingPiece is one slot of a pending stripe.
type pendingPiece struct {
	provider did.DID
	// allocation is the slot's /blob/allocate task.
	allocation cid.Cid
	// digest is the digest the slot's put reported, nil until it is concluded.
	digest multihash.Multihash
	// failed says the slot's put was concluded without a usable digest.
	failed bool
	// put is the encoded receipt of the slot's put, once it is concluded.
	put []byte
}

// readPending returns the pending stripe of a /stripe/add task, or nil when
// there is none.
func readPending(ctx context.Context, db taskrunner.Querier, task string) (*pendingStripe, error) {
	var p pendingStripe
	var space, accept string
	var scheme []byte
	var size int64
	err := db.QueryRow(ctx, `
		SELECT space, accept, scheme, size, outcome, accepting, cause, issued, settled_at IS NOT NULL, expires_at
		FROM stripe_pending WHERE task = $1
	`, task).Scan(&space, &accept, &scheme, &size, &p.outcome, &p.accepting, &p.cause, &p.issued, &p.settled, &p.expires)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading pending stripe: %w", err)
	}
	if p.space, err = did.Parse(space); err != nil {
		return nil, fmt.Errorf("parsing space: %w", err)
	}
	if p.accept, err = cid.Decode(accept); err != nil {
		return nil, fmt.Errorf("parsing accept task: %w", err)
	}
	if err := p.scheme.UnmarshalCBOR(bytes.NewReader(scheme)); err != nil {
		return nil, fmt.Errorf("decoding scheme: %w", err)
	}
	p.size = uint64(size)

	rows, err := db.Query(ctx, `
		SELECT provider, allocation, digest, failed, put FROM stripe_pending_piece WHERE task = $1 ORDER BY slot ASC
	`, task)
	if err != nil {
		return nil, fmt.Errorf("reading pending pieces: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var piece pendingPiece
		var provider, allocation string
		var digest *string
		if err := rows.Scan(&provider, &allocation, &digest, &piece.failed, &piece.put); err != nil {
			return nil, fmt.Errorf("reading pending pieces: %w", err)
		}
		if piece.provider, err = did.Parse(provider); err != nil {
			return nil, fmt.Errorf("parsing provider: %w", err)
		}
		if piece.allocation, err = cid.Decode(allocation); err != nil {
			return nil, fmt.Errorf("parsing allocation task: %w", err)
		}
		if digest != nil {
			if piece.digest, err = digestutil.Parse(*digest); err != nil {
				return nil, fmt.Errorf("parsing digest: %w", err)
			}
		}
		p.pieces = append(p.pieces, piece)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading pending pieces: %w", err)
	}
	return &p, nil
}

// slotTasks are the tasks a slot's piece is accepted with.
type slotTasks struct {
	// accept is the slot's /blob/accept task, as the stripe's accept names
	// it.
	accept cid.Cid
	put    ucan.Invocation
	// blob is the piece as the allocation named it.
	blob blobcmds.BlobSpec
}

// issuedTasks are the tasks issued for a pending stripe.
type issuedTasks struct {
	// accept is the stripe's /stripe/accept invocation.
	accept ucan.Invocation
	// slots holds each slot's tasks, in slot order.
	slots []slotTasks
}

// tasks reads the tasks issued for the stripe from its record, following the
// stripe's /stripe/accept invocation to each slot's accept, put and
// allocation.
func (p *pendingStripe) tasks() (*issuedTasks, error) {
	issued, err := container.Decode(p.issued)
	if err != nil {
		return nil, fmt.Errorf("decoding the stripe's tasks: %w", err)
	}
	byTask := map[cid.Cid]ucan.Invocation{}
	for _, inv := range issued.Invocations() {
		byTask[inv.Task().Link()] = inv
	}
	accInv, ok := byTask[p.accept]
	if !ok {
		return nil, errors.New("the stripe's tasks do not include its accept")
	}
	var accArgs stripecmds.AcceptArguments
	if err := accArgs.UnmarshalCBOR(bytes.NewReader(accInv.ArgumentsBytes())); err != nil {
		return nil, fmt.Errorf("decoding the stripe accept arguments: %w", err)
	}
	if len(accArgs.Accept) != len(p.pieces) {
		return nil, fmt.Errorf("the stripe accept names %d accepts for %d slots", len(accArgs.Accept), len(p.pieces))
	}

	out := &issuedTasks{accept: accInv, slots: make([]slotTasks, len(p.pieces))}
	for i, named := range accArgs.Accept {
		accept, ok := byTask[named.Task]
		if !ok {
			return nil, fmt.Errorf("the stripe's tasks do not include the accept of slot %d", i)
		}
		var acceptArgs blobcmds.AcceptArguments
		if err := acceptArgs.UnmarshalCBOR(bytes.NewReader(accept.ArgumentsBytes())); err != nil {
			return nil, fmt.Errorf("decoding the accept arguments of slot %d: %w", i, err)
		}
		put, ok := byTask[acceptArgs.Put.Task]
		if !ok {
			return nil, fmt.Errorf("the stripe's tasks do not include the put of slot %d", i)
		}
		var putArgs httpcmds.PutArguments
		if err := putArgs.UnmarshalCBOR(bytes.NewReader(put.ArgumentsBytes())); err != nil {
			return nil, fmt.Errorf("decoding the put arguments of slot %d: %w", i, err)
		}
		if putArgs.Destination.Task != p.pieces[i].allocation {
			return nil, fmt.Errorf("the put of slot %d does not send to the slot's allocation", i)
		}
		alloc, ok := byTask[putArgs.Destination.Task]
		if !ok {
			return nil, fmt.Errorf("the stripe's tasks do not include the allocation of slot %d", i)
		}
		var allocArgs blobcmds.AllocateArguments
		if err := allocArgs.UnmarshalCBOR(bytes.NewReader(alloc.ArgumentsBytes())); err != nil {
			return nil, fmt.Errorf("decoding the allocate arguments of slot %d: %w", i, err)
		}
		out.slots[i] = slotTasks{accept: named.Task, put: put, blob: allocArgs.Blob}
	}
	return out, nil
}

// answer is what a /stripe/add delivered again is answered with, as an
// encoded container: the tasks issued for the stripe and the receipts of its
// allocations, the receipts of the puts concluded since, and the stripe's
// outcome once it is decided.
func (p *pendingStripe) answer() ([]byte, error) {
	issued, err := container.Decode(p.issued)
	if err != nil {
		return nil, fmt.Errorf("decoding the stripe's tasks: %w", err)
	}
	invs := issued.Invocations()
	rcpts := issued.Receipts()
	for slot, piece := range p.pieces {
		if piece.put == nil {
			continue
		}
		rcpt, err := receipt.Decode(piece.put)
		if err != nil {
			return nil, fmt.Errorf("decoding the put receipt of slot %d: %w", slot, err)
		}
		rcpts = append(rcpts, rcpt)
	}
	if p.outcome != nil {
		outcome, err := container.Decode(p.outcome)
		if err != nil {
			return nil, fmt.Errorf("decoding the outcome: %w", err)
		}
		invs = append(invs, outcome.Invocations()...)
		rcpts = append(rcpts, outcome.Receipts()...)
	}
	encoded, err := container.Encode(container.Raw, container.New(
		container.WithInvocations(invs...),
		container.WithReceipts(rcpts...),
	))
	if err != nil {
		return nil, fmt.Errorf("encoding the answer: %w", err)
	}
	return encoded, nil
}

// outcome is how a stripe's /stripe/accept ends: with ok or with failure,
// and with the invocations and receipts that go with its receipt.
type outcome struct {
	ok      *stripecmds.AcceptOK
	failure *edm.ErrorModel
	invs    []ucan.Invocation
	rcpts   []ucan.Receipt
}

// fault is a failure to settle a stripe that says nothing about the stripe:
// a storage node that did not answer, which is tried again, or records that
// cannot be read, which is not.
type fault struct {
	err       error
	permanent bool
}

func (f *fault) Error() string { return f.err.Error() }
func (f *fault) Unwrap() error { return f.err }

// retry is the fault of something that did not answer.
func retry(format string, args ...any) error {
	return &fault{err: fmt.Errorf(format, args...)}
}

// broken is the fault of records that cannot be read.
func broken(format string, args ...any) error {
	return &fault{err: fmt.Errorf(format, args...), permanent: true}
}

func allSlots(int) bool { return true }

func failed(name, format string, args ...any) *outcome {
	return &outcome{failure: &edm.ErrorModel{ErrorName: name, Message: fmt.Sprintf(format, args...)}}
}

// accept is the [ActionAccept] handler. Its subject is the stripe's
// /stripe/add task link, and its result is the encoded outcome.
//
// The outcome is decided once. It is committed with the pending stripe, and
// with the stripe when there is one, before the receipt is written to the
// agent store, so a run that fails afterwards publishes the same receipt
// again. A settled stripe is kept for a while, to answer its /stripe/add
// delivered again, and then forgotten.
func (t *Tasks) accept(ctx context.Context, ex *taskrunner.Exec, task taskrunner.Task) ([]byte, error) {
	add, err := cid.Decode(task.Subject)
	if err != nil {
		return nil, taskrunner.Permanent(fmt.Errorf("parsing subject: %w", err))
	}
	pending, err := readPending(ctx, ex.DB(), task.Subject)
	if err != nil {
		return nil, err
	}
	// A stripe that was forgotten has no record.
	if pending == nil {
		return nil, nil
	}
	var args AcceptArgs
	if err := args.UnmarshalCBOR(bytes.NewReader(task.Args)); err != nil {
		return nil, taskrunner.Permanent(fmt.Errorf("decoding accept arguments: %w", err))
	}
	// A task queued for a stripe that was forgotten is not for the stripe
	// its /stripe/add was allocated again for, whatever has become of that
	// one.
	if args.Accept != pending.accept.String() {
		return nil, nil
	}
	if pending.settled {
		return pending.outcome, nil
	}
	if pending.outcome != nil {
		return t.publish(ctx, ex, task.Subject, pending, pending.outcome)
	}
	log := t.log.With(zap.Stringer("cause", add), zap.Stringer("space", pending.space))
	complete := true
	for _, piece := range pending.pieces {
		if piece.digest == nil && !piece.failed {
			complete = false
		}
	}

	var out *outcome
	switch {
	case complete:
		out, err = t.decide(ctx, ex, add, pending, log)
		var f *fault
		permanent := errors.As(err, &f) && f.permanent
		switch {
		case err == nil:
		case args.Expire && (permanent || task.Attempt >= acceptRetry.Attempts-1):
			// Past its deadline a stripe is not left pending for an error
			// that has outlasted every attempt, whatever the error. Nothing
			// runs for the stripe after this task.
			log.Warn("giving up on a stripe that could not be settled by its deadline", zap.Error(err))
			t.reject(ctx, pending, allSlots, log)
			out = failed(stripecmds.StripeExpiredErrorName, "the stripe could not be completed by its deadline")
		case permanent:
			return nil, taskrunner.Permanent(err)
		case f != nil && task.Attempt >= acceptRetry.Attempts-1:
			// A node that has not answered in any attempt is not waited for
			// until the deadline: the client learns now that the write
			// failed, and tries again on nodes chosen afresh.
			log.Warn("giving up on a stripe with a storage node that did not answer", zap.Error(err))
			t.reject(ctx, pending, allSlots, log)
			out = failed(stripecmds.PieceNotAcceptedErrorName, "a storage node did not answer the accept of its piece")
		default:
			return nil, err
		}
	case args.Expire:
		t.reject(ctx, pending, allSlots, log)
		out = failed(stripecmds.StripeExpiredErrorName, "the puts of the stripe were not all concluded by its deadline")
	default:
		// Puts are still to come.
		return nil, nil
	}

	var rcpt ucan.Receipt
	if out.failure != nil {
		log.Warn("stripe not accepted", zap.String("name", out.failure.ErrorName), zap.String("message", out.failure.Message))
		rcpt, err = receipt.IssueErr(t.id, pending.accept, out.failure)
	} else {
		log.Debug("stripe accepted", zap.Stringer("stripe", out.ok.Stripe))
		rcpt, err = receipt.IssueOK(t.id, pending.accept, out.ok)
	}
	if err != nil {
		return nil, fmt.Errorf("issuing the stripe accept receipt: %w", err)
	}
	if out.failure != nil && pending.accepting {
		if err := t.releaseAccepted(ctx, ex, pending, rcpt); err != nil {
			return nil, err
		}
	}
	encoded, err := container.Encode(container.Raw, container.New(
		container.WithInvocations(out.invs...),
		container.WithReceipts(append([]ucan.Receipt{rcpt}, out.rcpts...)...),
	))
	if err != nil {
		return nil, fmt.Errorf("encoding the outcome: %w", err)
	}
	if err := ex.Write(ctx, `UPDATE stripe_pending SET outcome = $2 WHERE task = $1`, task.Subject, encoded); err != nil {
		return nil, err
	}
	// The nodes have accepted their pieces, and only the rows listed so far
	// record that.
	if err := ex.Checkpoint(ctx); err != nil {
		return nil, err
	}
	return t.publish(ctx, ex, task.Subject, pending, encoded)
}

// releaseAccepted queues an [ActionRelease] for each piece of a stripe that
// failed after its nodes were asked to accept, with the task. Which nodes
// accepted is not always known, so every piece is released: a node that holds
// no claim made for the stripe has nothing to drop.
//
// Each release shows its node the stripe's /stripe/accept and failure, the
// receipt of that task, and the /stripe/add its piece was allocated for.
func (t *Tasks) releaseAccepted(ctx context.Context, ex *taskrunner.Exec, pending *pendingStripe, failure ucan.Receipt) error {
	issued, err := pending.tasks()
	if err != nil {
		return broken("reading the stripe's tasks: %w", err)
	}
	accInv := issued.accept
	added, err := container.Decode(pending.cause)
	if err != nil {
		return broken("decoding the stripe add the stripe was allocated for: %w", err)
	}
	cause, err := container.Encode(container.Raw, container.New(
		container.WithInvocations(append([]ucan.Invocation{accInv}, added.Invocations()...)...),
		container.WithDelegations(added.Delegations()...),
		container.WithReceipts(failure),
	))
	if err != nil {
		return fmt.Errorf("encoding the cause of the releases: %w", err)
	}
	var specs []taskrunner.Spec
	for _, piece := range pending.pieces {
		if piece.digest == nil {
			continue
		}
		var args bytes.Buffer
		if err := (&ReleaseArgs{
			Space:    pending.space.String(),
			Provider: piece.provider.String(),
			Digest:   piece.digest,
			Cause:    cause,
		}).MarshalCBOR(&args); err != nil {
			return fmt.Errorf("encoding release arguments: %w", err)
		}
		specs = append(specs, taskrunner.Spec{
			Queue:   taskqueue.SpaceNodePiece,
			Subject: taskqueue.SpaceNodePieceSubject(pending.space, piece.provider, piece.digest),
			Action:  ActionRelease,
			Args:    args.Bytes(),
		})
	}
	if _, err := ex.SubmitAll(ctx, specs); err != nil {
		return fmt.Errorf("submitting releases: %w", err)
	}
	return nil
}

// publish writes a decided outcome to the agent store, where the receipt is
// read by its task, marks the stripe settled, and queues [ActionForget] for
// when the settled stripe is no longer kept.
func (t *Tasks) publish(ctx context.Context, ex *taskrunner.Exec, subject string, pending *pendingStripe, encoded []byte) ([]byte, error) {
	msg, err := container.Decode(encoded)
	if err != nil {
		return nil, taskrunner.Permanent(fmt.Errorf("decoding the outcome: %w", err))
	}
	if err := t.agent.Write(ctx, msg, agent.Index(msg)); err != nil {
		return nil, fmt.Errorf("writing the outcome: %w", err)
	}
	if err := ex.Write(ctx, `UPDATE stripe_pending SET settled_at = NOW() WHERE task = $1`, subject); err != nil {
		return nil, err
	}
	var forgetArgs bytes.Buffer
	if err := (&ForgetArgs{Accept: pending.accept.String()}).MarshalCBOR(&forgetArgs); err != nil {
		return nil, fmt.Errorf("encoding forget arguments: %w", err)
	}
	forget := forgetAt(pending, time.Now())
	if _, err := ex.Submit(ctx, taskrunner.Spec{
		Queue:     taskqueue.Stripe,
		Subject:   subject,
		Action:    ActionForget,
		Args:      forgetArgs.Bytes(),
		NotBefore: &forget,
	}); err != nil {
		return nil, fmt.Errorf("submitting %s: %w", ActionForget, err)
	}
	return encoded, nil
}

// forgetAt is when a stripe settled at now is no longer kept. Two things
// need its row until then. The /stripe/add can be delivered again until it
// expires. And a put can be concluded for as long as an upload address takes
// bytes, and is known for a stripe's put by the row.
func forgetAt(pending *pendingStripe, now time.Time) time.Time {
	at := replayableUntil(pending, now)
	if pending.expires.After(at) {
		return pending.expires
	}
	return at
}

// replayableUntil is when the /stripe/add of a stripe settled at now can no
// longer be answered again from its row: when it expires. An add is refused
// unless it expires within [MaxAddValidity], which is the answer for a row
// whose add cannot be read.
func replayableUntil(pending *pendingStripe, now time.Time) time.Time {
	latest := now.Add(MaxAddValidity + AddValiditySkew)
	added, err := container.Decode(pending.cause)
	if err != nil {
		return latest
	}
	for _, inv := range added.Invocations() {
		if inv.Command() != stripecmds.Add.Command {
			continue
		}
		if exp := inv.Expiration(); exp != nil && int64(*exp) < latest.Unix() {
			return time.Unix(int64(*exp), 0)
		}
	}
	return latest
}

// forget is the [ActionForget] handler. Its subject is the stripe's
// /stripe/add task link.
func forget(ctx context.Context, ex *taskrunner.Exec, task taskrunner.Task) ([]byte, error) {
	var args ForgetArgs
	if err := args.UnmarshalCBOR(bytes.NewReader(task.Args)); err != nil {
		return nil, taskrunner.Permanent(fmt.Errorf("decoding forget arguments: %w", err))
	}
	// The row of a stripe the same /stripe/add was allocated again for is
	// not this task's to delete.
	return nil, ex.Write(ctx, `
		DELETE FROM stripe_pending WHERE task = $1 AND accept = $2 AND settled_at IS NOT NULL
	`, task.Subject, args.Accept)
}

// decide works out how the stripe's /stripe/accept ends, accepting the
// pieces on their nodes and listing the stripe's rows when it succeeds. An
// error is a [fault], or the task runner's own.
func (t *Tasks) decide(ctx context.Context, ex *taskrunner.Exec, add cid.Cid, pending *pendingStripe, log *zap.Logger) (*outcome, error) {
	digests := make([]multihash.Multihash, len(pending.pieces))
	for slot, piece := range pending.pieces {
		if piece.failed {
			t.reject(ctx, pending, allSlots, log)
			return failed(stripecmds.PutFailedErrorName, "the put of slot %d failed", slot), nil
		}
		digests[slot] = piece.digest
	}
	if pending.scheme.Copies != nil {
		for slot, digest := range digests {
			if !bytes.Equal(digest, digests[0]) {
				t.reject(ctx, pending, allSlots, log)
				return failed(stripecmds.DigestMismatchErrorName, "the copies in slots 0 and %d have different digests", slot), nil
			}
		}
	}

	record, err := stripecmds.RecordFor(pending.scheme, pending.size, digests)
	if err != nil {
		return nil, broken("building the stripe record: %w", err)
	}
	var encoded bytes.Buffer
	if err := record.MarshalCBOR(&encoded); err != nil {
		return nil, broken("encoding the stripe record: %w", err)
	}
	stripe, err := record.Link()
	if err != nil {
		return nil, broken("linking the stripe record: %w", err)
	}
	log = log.With(zap.Stringer("stripe", stripe))

	// From here to the commit nothing else is done for the stripe in this
	// space.
	var holdArgs bytes.Buffer
	if err := (&HoldArgs{Space: pending.space.String(), Stripe: stripe.String()}).MarshalCBOR(&holdArgs); err != nil {
		return nil, broken("encoding hold arguments: %w", err)
	}
	held, err := ex.Run(ctx, taskrunner.Spec{
		Queue:   taskqueue.SpaceStripe,
		Subject: taskqueue.SpaceStripeSubject(pending.space, stripe),
		Action:  ActionHold,
		Args:    holdArgs.Bytes(),
	})
	if err != nil {
		return nil, fmt.Errorf("taking the stripe's turn: %w", err)
	}
	if len(held) > 0 && pending.accepting {
		// Another add stored the stripe between attempts of this one, after
		// nodes had been asked to accept its pieces. Failing is what has the
		// claims they took released, where the stored stripe does not rely
		// on them.
		log.Debug("space came to hold the stripe while its pieces were being accepted")
		t.reject(ctx, pending, allSlots, log)
		return failed(stripecmds.StripeExistsErrorName, "the space came to hold the stripe from another add"), nil
	}
	if len(held) > 0 {
		// The space holds the stripe: the pieces it holds stay, and the new
		// ones are not wanted.
		sites, commitments, err := heldSites(ctx, ex.DB(), pending.space, stripe)
		if err != nil {
			return nil, err
		}
		log.Debug("space already holds the stripe")
		t.reject(ctx, pending, allSlots, log)
		return &outcome{ok: &stripecmds.AcceptOK{Stripe: stripe, Site: sites}, invs: commitments}, nil
	}

	// A node may hold a claim for the stripe from here on. That is recorded
	// before any node is asked, so a release of the same claim leaves it
	// while the stripe is undecided, and the stripe releases it if it fails.
	// A stripe the space already holds asks no node, and is not marked: it
	// would keep a claim it never comes to rely on. The checkpoint keeps the
	// stripe's turn.
	if !pending.accepting {
		if err := ex.Write(ctx, `UPDATE stripe_pending SET accepting = TRUE WHERE task = $1`, add.String()); err != nil {
			return nil, err
		}
		if err := ex.Checkpoint(ctx); err != nil {
			return nil, err
		}
		pending.accepting = true
	}

	issued, err := pending.tasks()
	if err != nil {
		return nil, broken("reading the stripe's tasks: %w", err)
	}
	slots := issued.slots
	// Each piece's turn on its node is taken before the node is asked to
	// accept it, and kept until the piece's row commits, so a release of
	// the same claim runs wholly before or wholly after. Turns are taken in
	// subject order, so two stripes that share pieces never wait on each
	// other.
	turns := map[string][]byte{}
	for _, piece := range pending.pieces {
		var args bytes.Buffer
		if err := (&PieceArgs{Space: pending.space.String(), Provider: piece.provider.String(), Digest: piece.digest}).MarshalCBOR(&args); err != nil {
			return nil, broken("encoding piece arguments: %w", err)
		}
		turns[taskqueue.SpaceNodePieceSubject(pending.space, piece.provider, piece.digest)] = args.Bytes()
	}
	for _, subject := range slices.Sorted(maps.Keys(turns)) {
		if _, err := ex.Run(ctx, taskrunner.Spec{
			Queue:   taskqueue.SpaceNodePiece,
			Subject: subject,
			Action:  ActionAdd,
			Args:    turns[subject],
		}); err != nil {
			return nil, fmt.Errorf("taking the turn of a piece: %w", err)
		}
	}
	accepted := make([]*acceptedPiece, len(pending.pieces))
	errs := make([]error, len(pending.pieces))
	nodeCtx, cancel := context.WithTimeout(ctx, nodeTimeout)
	defer cancel()
	var wg sync.WaitGroup
	for slot := range pending.pieces {
		wg.Go(func() {
			accepted[slot], errs[slot] = t.acceptPiece(nodeCtx, pending.space, pending.pieces[slot], slots[slot])
		})
	}
	wg.Wait()
	refused := -1
	for slot, err := range errs {
		var refusal *refusedError
		switch {
		case err == nil:
		case errors.As(err, &refusal):
			log.Warn("storage node did not accept its piece", zap.Int("slot", slot), zap.Error(err))
			if refused < 0 {
				refused = slot
			}
		case errors.As(err, new(*fault)):
			return nil, err
		default:
			return nil, retry("accepting the piece of slot %d: %w", slot, err)
		}
	}
	if refused >= 0 {
		t.reject(ctx, pending, func(slot int) bool { return accepted[slot] == nil }, log)
		return failed(stripecmds.PieceNotAcceptedErrorName, "the storage node of slot %d did not accept its piece", refused), nil
	}

	out := &outcome{ok: &stripecmds.AcceptOK{Stripe: stripe}}
	if err := ex.Write(ctx, `
		INSERT INTO stripe (space, stripe, record, cause) VALUES ($1, $2, $3, $4)
		ON CONFLICT (space, stripe) DO NOTHING
	`, pending.space.String(), stripe.String(), encoded.Bytes(), add.String()); err != nil {
		return nil, err
	}
	for slot, piece := range accepted {
		if err := ex.Write(ctx, `
			INSERT INTO stripe_piece (space, stripe, slot, provider, digest, site) VALUES ($1, $2, $3, $4, $5, $6)
			ON CONFLICT (space, stripe, slot) DO NOTHING
		`, pending.space.String(), stripe.String(), slot, pending.pieces[slot].provider.String(),
			digestutil.Format(digests[slot]), piece.commitment); err != nil {
			return nil, err
		}
		out.ok.Site = append(out.ok.Site, piece.site)
		out.invs = append(out.invs, piece.invs...)
		out.rcpts = append(out.rcpts, piece.rcpts...)
	}
	return out, nil
}

// hold is the [ActionHold] handler. Its result is the /stripe/add task link
// that stored the stripe in the space, and nothing when the space does not
// hold the stripe.
func hold(ctx context.Context, ex *taskrunner.Exec, task taskrunner.Task) ([]byte, error) {
	var args HoldArgs
	if err := args.UnmarshalCBOR(bytes.NewReader(task.Args)); err != nil {
		return nil, fmt.Errorf("decoding hold arguments: %w", err)
	}
	var cause string
	err := ex.DB().QueryRow(ctx, `
		SELECT cause FROM stripe WHERE space = $1 AND stripe = $2
	`, args.Space, args.Stripe).Scan(&cause)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading stripe: %w", err)
	}
	return []byte(cause), nil
}

// heldSites returns the location commitments of the pieces of a stripe a
// space holds, in slot order, and their links.
func heldSites(ctx context.Context, db taskrunner.Querier, space did.DID, stripe cid.Cid) ([]cid.Cid, []ucan.Invocation, error) {
	rows, err := db.Query(ctx, `
		SELECT site FROM stripe_piece WHERE space = $1 AND stripe = $2 ORDER BY slot ASC
	`, space.String(), stripe.String())
	if err != nil {
		return nil, nil, fmt.Errorf("reading the pieces of the stripe the space holds: %w", err)
	}
	defer rows.Close()
	var sites []cid.Cid
	var commitments []ucan.Invocation
	for rows.Next() {
		var encoded []byte
		if err := rows.Scan(&encoded); err != nil {
			return nil, nil, fmt.Errorf("reading the pieces of the stripe the space holds: %w", err)
		}
		commitment, err := invocation.Decode(encoded)
		if err != nil {
			return nil, nil, broken("decoding the location commitment of a piece the space holds: %w", err)
		}
		sites = append(sites, commitment.Link())
		commitments = append(commitments, commitment)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("reading the pieces of the stripe the space holds: %w", err)
	}
	return sites, commitments, nil
}

// acceptedPiece is a piece its storage node accepted.
type acceptedPiece struct {
	// site is the link of the node's location commitment.
	site cid.Cid
	// commitment is the encoded location commitment.
	commitment []byte
	invs       []ucan.Invocation
	rcpts      []ucan.Receipt
}

// refusedError is a storage node's answer that it does not accept a piece, or
// an acceptance that cannot be used.
type refusedError struct{ err error }

func (e *refusedError) Error() string { return e.err.Error() }
func (e *refusedError) Unwrap() error { return e.err }

// acceptPiece asks a slot's storage node to accept its piece. The error is a
// [refusedError] when the node answered and the piece is not accepted.
func (t *Tasks) acceptPiece(ctx context.Context, space did.DID, piece pendingPiece, slot slotTasks) (*acceptedPiece, error) {
	putRcpt, err := receipt.Decode(piece.put)
	if err != nil {
		return nil, broken("decoding the put receipt: %w", err)
	}
	info, err := t.router.GetProviderInfo(ctx, piece.provider)
	if err != nil {
		return nil, fmt.Errorf("getting storage provider info: %w", err)
	}
	client, err := t.nodes.Client(info.ID, info.Endpoint)
	if err != nil {
		return nil, fmt.Errorf("creating client: %w", err)
	}
	// Without a nonce the accept is the same task each time it is tried.
	ok, inv, rcpt, meta, err := client.Accept(ctx, &piriclient.AcceptRequest{
		Space:         space,
		Blob:          slot.blob,
		Put:           slot.put.Task().Link(),
		PutInvocation: slot.put,
		PutReceipt:    putRcpt,
	}, ucanlib.NewContainerProofStore(info.Proofs), invocation.WithNoNonce())
	if err != nil {
		var model edm.ErrorModel
		if errors.As(err, &model) {
			return nil, &refusedError{err}
		}
		return nil, err
	}
	// The node recorded this task as the one that made its claim, and
	// releases the claim for a failed stripe only if the stripe names it.
	if inv.Task().Link() != slot.accept {
		return nil, broken("the piece was accepted with task %s, and the stripe names %s", inv.Task().Link(), slot.accept)
	}

	out := &acceptedPiece{site: ok.Site, invs: []ucan.Invocation{inv}, rcpts: []ucan.Receipt{rcpt}}
	var commitment ucan.Invocation
	if meta != nil {
		out.invs = append(out.invs, meta.Invocations()...)
		out.rcpts = append(out.rcpts, meta.Receipts()...)
		for _, attached := range meta.Invocations() {
			if attached.Link() == ok.Site {
				commitment = attached
			}
		}
	}
	// The node computed the digest of the bytes it holds, and its location
	// commitment names it. A commitment to other content does not show the
	// node holds the piece the put reported.
	if err := checkLocationContent(commitment, piece.digest); err != nil {
		return nil, &refusedError{err}
	}
	if out.commitment, err = invocation.Encode(commitment); err != nil {
		return nil, broken("encoding the location commitment: %w", err)
	}
	return out, nil
}

// checkLocationContent checks that commitment is a location commitment for
// digest.
func checkLocationContent(commitment ucan.Invocation, digest multihash.Multihash) error {
	if commitment == nil {
		return errors.New("location commitment not in the response")
	}
	if commitment.Command() != assertcmds.Location.Command {
		return fmt.Errorf("site is a %s invocation", commitment.Command())
	}
	var args assertcmds.LocationArguments
	if err := args.UnmarshalCBOR(bytes.NewReader(commitment.ArgumentsBytes())); err != nil {
		return fmt.Errorf("decoding location commitment: %w", err)
	}
	if !bytes.Equal(args.Content, digest) {
		return fmt.Errorf("location commitment names %s, put reports %s",
			digestutil.Format(args.Content), digestutil.Format(digest))
	}
	return nil
}

// reject asks the storage node of each slot that which selects to drop its
// allocation. A node that cannot be reached is logged and skipped: its
// allocation expires on its own.
func (t *Tasks) reject(ctx context.Context, pending *pendingStripe, which func(slot int) bool, log *zap.Logger) {
	ctx, cancel := context.WithTimeout(ctx, nodeTimeout)
	defer cancel()
	var wg sync.WaitGroup
	for slot, piece := range pending.pieces {
		if !which(slot) {
			continue
		}
		allocation := piece.allocation
		wg.Go(func() {
			log := log.With(zap.Int("slot", slot), zap.Stringer("provider", piece.provider), zap.Stringer("allocation", allocation))
			info, err := t.router.GetProviderInfo(ctx, piece.provider)
			if err != nil {
				log.Warn("failed to get storage provider info to reject stripe allocation", zap.Error(err))
				return
			}
			client, err := t.nodes.Client(info.ID, info.Endpoint)
			if err != nil {
				log.Warn("failed to create client to reject stripe allocation", zap.Error(err))
				return
			}
			_, inv, rcpt, err := client.Reject(ctx, &blobcmds.RejectArguments{Allocation: allocation}, ucanlib.NewContainerProofStore(info.Proofs))
			if err != nil {
				log.Warn("failed to reject stripe allocation", zap.Error(err))
				return
			}
			msg := container.New(container.WithInvocations(inv), container.WithReceipts(rcpt))
			if err := t.agent.Write(ctx, msg, agent.Index(msg)); err != nil {
				log.Warn("failed to write agent message for rejected stripe allocation", zap.Error(err))
			}
		})
	}
	wg.Wait()
}
