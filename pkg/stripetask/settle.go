//go:build !codegen

package stripetask

import (
	"bytes"
	"context"
	"errors"
	"fmt"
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
	space  did.DID
	scheme stripecmds.Scheme
	size   uint64
	// outcome is the encoded outcome, once it is decided.
	outcome []byte
	pieces  []pendingPiece
}

// pendingPiece is one slot of a pending stripe.
type pendingPiece struct {
	provider did.DID
	// digest is the digest the slot's put reported, nil until it is concluded.
	digest multihash.Multihash
	// failed says the slot's put was concluded without a usable digest.
	failed bool
	// put is the encoded receipt that reported digest.
	put []byte
}

// readPending returns the pending stripe of a /stripe/add task, or nil when
// there is none.
func readPending(ctx context.Context, db taskrunner.Querier, task string) (*pendingStripe, error) {
	var p pendingStripe
	var space string
	var scheme []byte
	var size int64
	err := db.QueryRow(ctx, `
		SELECT space, scheme, size, outcome FROM stripe_pending WHERE task = $1
	`, task).Scan(&space, &scheme, &size, &p.outcome)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading pending stripe: %w", err)
	}
	if p.space, err = did.Parse(space); err != nil {
		return nil, fmt.Errorf("parsing space: %w", err)
	}
	if err := p.scheme.UnmarshalCBOR(bytes.NewReader(scheme)); err != nil {
		return nil, fmt.Errorf("decoding scheme: %w", err)
	}
	p.size = uint64(size)

	rows, err := db.Query(ctx, `
		SELECT provider, digest, failed, put FROM stripe_pending_piece WHERE task = $1 ORDER BY slot ASC
	`, task)
	if err != nil {
		return nil, fmt.Errorf("reading pending pieces: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var piece pendingPiece
		var provider string
		var digest *string
		if err := rows.Scan(&provider, &digest, &piece.failed, &piece.put); err != nil {
			return nil, fmt.Errorf("reading pending pieces: %w", err)
		}
		if piece.provider, err = did.Parse(provider); err != nil {
			return nil, fmt.Errorf("parsing provider: %w", err)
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

// stripeTasks are the tasks /stripe/add issued for a stripe.
type stripeTasks struct {
	// accept is the /stripe/accept task the add promised.
	accept cid.Cid
	// slots holds each slot's tasks, in slot order.
	slots []slotTasks
}

// slotTasks are the tasks of one slot.
type slotTasks struct {
	alloc ucan.Invocation
	put   ucan.Invocation
	// blob is the piece as the allocation named it.
	blob blobcmds.BlobSpec
}

// tasksOf reads the tasks of the stripe of a /stripe/add from the agent
// store, following the add's receipt.
func (t *Tasks) tasksOf(ctx context.Context, add cid.Cid, slots int) (*stripeTasks, error) {
	addRcpt, err := t.agent.GetReceipt(ctx, add)
	if err != nil {
		return nil, fmt.Errorf("getting the stripe add receipt: %w", err)
	}
	o, _ := addRcpt.Out().Unpack()
	var addOK stripecmds.AddOK
	if addRcpt.Out().IsErr() {
		return nil, taskrunner.Permanent(errors.New("the stripe add failed"))
	}
	if err := addOK.UnmarshalCBOR(bytes.NewReader(o)); err != nil {
		return nil, taskrunner.Permanent(fmt.Errorf("decoding the stripe add result: %w", err))
	}
	accInv, err := t.agent.GetInvocation(ctx, addOK.Site.Task)
	if err != nil {
		return nil, fmt.Errorf("getting the stripe accept invocation: %w", err)
	}
	var accArgs stripecmds.AcceptArguments
	if err := accArgs.UnmarshalCBOR(bytes.NewReader(accInv.ArgumentsBytes())); err != nil {
		return nil, taskrunner.Permanent(fmt.Errorf("decoding the stripe accept arguments: %w", err))
	}
	if len(accArgs.Put) != slots {
		return nil, taskrunner.Permanent(fmt.Errorf("the stripe accept names %d puts for %d slots", len(accArgs.Put), slots))
	}

	out := &stripeTasks{accept: addOK.Site.Task, slots: make([]slotTasks, slots)}
	putTasks := make([]cid.Cid, slots)
	for i, put := range accArgs.Put {
		putTasks[i] = put.Task
	}
	putInvs, err := t.agent.GetInvocations(ctx, putTasks)
	if err != nil {
		return nil, fmt.Errorf("getting the put invocations: %w", err)
	}
	allocTasks := make([]cid.Cid, slots)
	for i, task := range putTasks {
		put, ok := putInvs[task]
		if !ok {
			return nil, fmt.Errorf("getting the put invocation of slot %d: %w", i, agent.ErrInvocationNotFound)
		}
		var putArgs httpcmds.PutArguments
		if err := putArgs.UnmarshalCBOR(bytes.NewReader(put.ArgumentsBytes())); err != nil {
			return nil, taskrunner.Permanent(fmt.Errorf("decoding the put arguments of slot %d: %w", i, err))
		}
		out.slots[i].put = put
		allocTasks[i] = putArgs.Destination.Task
	}
	allocInvs, err := t.agent.GetInvocations(ctx, allocTasks)
	if err != nil {
		return nil, fmt.Errorf("getting the allocate invocations: %w", err)
	}
	for i, task := range allocTasks {
		alloc, ok := allocInvs[task]
		if !ok {
			return nil, fmt.Errorf("getting the allocate invocation of slot %d: %w", i, agent.ErrInvocationNotFound)
		}
		var allocArgs blobcmds.AllocateArguments
		if err := allocArgs.UnmarshalCBOR(bytes.NewReader(alloc.ArgumentsBytes())); err != nil {
			return nil, taskrunner.Permanent(fmt.Errorf("decoding the allocate arguments of slot %d: %w", i, err))
		}
		out.slots[i].alloc = alloc
		out.slots[i].blob = allocArgs.Blob
	}
	return out, nil
}

// outcome is how a stripe's /stripe/accept ends: with ok or with failure,
// and with the invocations and receipts that go with its receipt.
type outcome struct {
	ok      *stripecmds.AcceptOK
	failure *edm.ErrorModel
	invs    []ucan.Invocation
	rcpts   []ucan.Receipt
}

func failed(name, format string, args ...any) *outcome {
	return &outcome{failure: &edm.ErrorModel{ErrorName: name, Message: fmt.Sprintf(format, args...)}}
}

// settle is the [ActionSettle] handler. Its subject is the stripe's
// /stripe/add task link, and its result is the encoded outcome.
//
// The outcome is decided once. It is committed with the pending stripe, and
// with the stripe when there is one, before the receipt is written to the
// agent store, so a run that fails afterwards publishes the same receipt
// again.
func (t *Tasks) settle(ctx context.Context, ex *taskrunner.Exec, task taskrunner.Task) ([]byte, error) {
	add, err := cid.Decode(task.Subject)
	if err != nil {
		return nil, taskrunner.Permanent(fmt.Errorf("parsing subject: %w", err))
	}
	pending, err := readPending(ctx, ex.DB(), task.Subject)
	if err != nil {
		return nil, err
	}
	// A stripe that is settled has no pending record.
	if pending == nil {
		return nil, nil
	}
	if pending.outcome != nil {
		return t.publish(ctx, ex, task.Subject, pending.outcome)
	}
	for _, piece := range pending.pieces {
		if piece.digest == nil && !piece.failed {
			return nil, nil
		}
	}
	log := t.log.With(zap.Stringer("cause", add), zap.Stringer("space", pending.space))

	tasks, err := t.tasksOf(ctx, add, len(pending.pieces))
	if err != nil {
		return nil, err
	}
	out, err := t.decide(ctx, ex, add, pending, tasks, log)
	if err != nil {
		return nil, err
	}

	var rcpt ucan.Receipt
	if out.failure != nil {
		log.Warn("stripe not accepted", zap.String("name", out.failure.ErrorName), zap.String("message", out.failure.Message))
		rcpt, err = receipt.IssueErr(t.id, tasks.accept, out.failure)
	} else {
		log.Debug("stripe accepted", zap.Stringer("stripe", out.ok.Stripe))
		rcpt, err = receipt.IssueOK(t.id, tasks.accept, out.ok)
	}
	if err != nil {
		return nil, fmt.Errorf("issuing the stripe accept receipt: %w", err)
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
	return t.publish(ctx, ex, task.Subject, encoded)
}

// publish writes a decided outcome to the agent store, where the receipt is
// read by its task, and deletes the pending stripe.
func (t *Tasks) publish(ctx context.Context, ex *taskrunner.Exec, subject string, encoded []byte) ([]byte, error) {
	msg, err := container.Decode(encoded)
	if err != nil {
		return nil, taskrunner.Permanent(fmt.Errorf("decoding the outcome: %w", err))
	}
	if err := t.agent.Write(ctx, msg, agent.Index(msg)); err != nil {
		return nil, fmt.Errorf("writing the outcome: %w", err)
	}
	if err := ex.Write(ctx, `DELETE FROM stripe_pending WHERE task = $1`, subject); err != nil {
		return nil, err
	}
	return encoded, nil
}

// decide works out how the stripe's /stripe/accept ends, accepting the
// pieces on their nodes and listing the stripe's rows when it succeeds. An
// error is a fault to try again after, such as a node that did not answer.
func (t *Tasks) decide(ctx context.Context, ex *taskrunner.Exec, add cid.Cid, pending *pendingStripe, tasks *stripeTasks, log *zap.Logger) (*outcome, error) {
	all := func(int) bool { return true }
	digests := make([]multihash.Multihash, len(pending.pieces))
	for slot, piece := range pending.pieces {
		if piece.failed {
			t.reject(ctx, pending, tasks, all, log)
			return failed(stripecmds.PutFailedErrorName, "the put of slot %d failed", slot), nil
		}
		digests[slot] = piece.digest
	}
	if pending.scheme.Copies != nil {
		for slot, digest := range digests {
			if !bytes.Equal(digest, digests[0]) {
				t.reject(ctx, pending, tasks, all, log)
				return failed(stripecmds.DigestMismatchErrorName, "the copies in slots 0 and %d have different digests", slot), nil
			}
		}
	}

	record, err := stripecmds.RecordFor(pending.scheme, pending.size, digests)
	if err != nil {
		return nil, taskrunner.Permanent(fmt.Errorf("building the stripe record: %w", err))
	}
	var encoded bytes.Buffer
	if err := record.MarshalCBOR(&encoded); err != nil {
		return nil, taskrunner.Permanent(fmt.Errorf("encoding the stripe record: %w", err))
	}
	stripe, err := record.Link()
	if err != nil {
		return nil, taskrunner.Permanent(fmt.Errorf("linking the stripe record: %w", err))
	}
	log = log.With(zap.Stringer("stripe", stripe))

	// From here to the commit nothing else is done for the stripe in this
	// space.
	var holdArgs bytes.Buffer
	if err := (&HoldArgs{Space: pending.space.String(), Stripe: stripe.String()}).MarshalCBOR(&holdArgs); err != nil {
		return nil, fmt.Errorf("encoding hold arguments: %w", err)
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
	if len(held) > 0 {
		// The space holds the stripe: the pieces it holds stay, and the new
		// ones are not wanted.
		cause, err := cid.Decode(string(held))
		if err != nil {
			return nil, taskrunner.Permanent(fmt.Errorf("parsing the cause of the stripe held: %w", err))
		}
		sites, commitments, err := t.heldSites(ctx, cause)
		if err != nil {
			return nil, err
		}
		log.Debug("space already holds the stripe")
		t.reject(ctx, pending, tasks, all, log)
		return &outcome{ok: &stripecmds.AcceptOK{Stripe: stripe, Site: sites}, invs: commitments}, nil
	}

	accepted := make([]*acceptedPiece, len(pending.pieces))
	errs := make([]error, len(pending.pieces))
	nodeCtx, cancel := context.WithTimeout(ctx, nodeTimeout)
	defer cancel()
	var wg sync.WaitGroup
	for slot := range pending.pieces {
		wg.Go(func() {
			accepted[slot], errs[slot] = t.acceptPiece(nodeCtx, pending.space, pending.pieces[slot], tasks.slots[slot])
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
		default:
			return nil, fmt.Errorf("accepting the piece of slot %d: %w", slot, err)
		}
	}
	if refused >= 0 {
		t.reject(ctx, pending, tasks, func(slot int) bool { return accepted[slot] == nil }, log)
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
			INSERT INTO stripe_piece (space, stripe, slot, provider, digest) VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (space, stripe, slot) DO NOTHING
		`, pending.space.String(), stripe.String(), slot, pending.pieces[slot].provider.String(),
			digestutil.Format(digests[slot])); err != nil {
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
// space holds, in slot order, and their links: the ones named by the
// /stripe/accept receipt of the /stripe/add that stored it.
func (t *Tasks) heldSites(ctx context.Context, cause cid.Cid) ([]cid.Cid, []ucan.Invocation, error) {
	addRcpt, err := t.agent.GetReceipt(ctx, cause)
	if err != nil {
		return nil, nil, fmt.Errorf("getting the receipt of the add that stored the stripe: %w", err)
	}
	o, _ := addRcpt.Out().Unpack()
	var addOK stripecmds.AddOK
	if err := addOK.UnmarshalCBOR(bytes.NewReader(o)); err != nil {
		return nil, nil, fmt.Errorf("decoding the result of the add that stored the stripe: %w", err)
	}
	page, err := t.agent.List(ctx, addOK.Site.Task)
	if err != nil {
		return nil, nil, fmt.Errorf("listing the messages of the accept that stored the stripe: %w", err)
	}
	for _, msg := range page.Results {
		rcpt, ok := msg.Receipt(addOK.Site.Task)
		if !ok || rcpt.Out().IsErr() {
			continue
		}
		o, _ := rcpt.Out().Unpack()
		var acceptOK stripecmds.AcceptOK
		if err := acceptOK.UnmarshalCBOR(bytes.NewReader(o)); err != nil {
			return nil, nil, fmt.Errorf("decoding the result of the accept that stored the stripe: %w", err)
		}
		byLink := map[cid.Cid]ucan.Invocation{}
		for _, inv := range msg.Invocations() {
			byLink[inv.Link()] = inv
		}
		commitments := make([]ucan.Invocation, 0, len(acceptOK.Site))
		for _, site := range acceptOK.Site {
			if inv, ok := byLink[site]; ok {
				commitments = append(commitments, inv)
			}
		}
		return acceptOK.Site, commitments, nil
	}
	return nil, nil, fmt.Errorf("getting the receipt of the accept that stored the stripe: %w", agent.ErrReceiptNotFound)
}

// acceptedPiece is a piece its storage node accepted.
type acceptedPiece struct {
	// site is the link of the node's location commitment.
	site  cid.Cid
	invs  []ucan.Invocation
	rcpts []ucan.Receipt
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
		return nil, taskrunner.Permanent(fmt.Errorf("decoding the put receipt: %w", err))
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
func (t *Tasks) reject(ctx context.Context, pending *pendingStripe, tasks *stripeTasks, which func(slot int) bool, log *zap.Logger) {
	ctx, cancel := context.WithTimeout(ctx, nodeTimeout)
	defer cancel()
	var wg sync.WaitGroup
	for slot, piece := range pending.pieces {
		if !which(slot) {
			continue
		}
		allocation := tasks.slots[slot].alloc.Task().Link()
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
