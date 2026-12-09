//go:build !codegen

package stripetask

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	blobcmds "github.com/fil-forge/libforge/commands/blob"
	stripecmds "github.com/fil-forge/libforge/commands/stripe"
	"github.com/fil-forge/libforge/digestutil"
	"github.com/fil-forge/libforge/taskrunner"
	ucanlib "github.com/fil-forge/libforge/ucan"
	"github.com/fil-forge/sprue/pkg/piriclient"
	"github.com/fil-forge/sprue/pkg/store/agent"
	blobregistry "github.com/fil-forge/sprue/pkg/store/blob_registry"
	"github.com/fil-forge/sprue/pkg/store/replica"
	"github.com/fil-forge/sprue/pkg/taskqueue"
	"github.com/fil-forge/ucantone/did"
	edm "github.com/fil-forge/ucantone/errors/datamodel"
	"github.com/fil-forge/ucantone/ipld/datamodel"
	"github.com/fil-forge/ucantone/ucan"
	"github.com/fil-forge/ucantone/ucan/container"
	"github.com/fil-forge/ucantone/ucan/invocation"
	"github.com/multiformats/go-multihash"
	"go.uber.org/zap"
)

// remove is the [ActionRemove] handler. Its subject is the stripe in its
// space.
//
// It deletes the stripe's rows and queues an [ActionRelease] for each piece,
// in one commit: the space stops holding the stripe as its claims start to
// be released.
func remove(ctx context.Context, ex *taskrunner.Exec, task taskrunner.Task) ([]byte, error) {
	var args RemoveArgs
	if err := args.UnmarshalCBOR(bytes.NewReader(task.Args)); err != nil {
		return nil, fmt.Errorf("decoding remove arguments: %w", err)
	}
	space, err := did.Parse(args.Space)
	if err != nil {
		return nil, fmt.Errorf("parsing space: %w", err)
	}

	rows, err := ex.DB().Query(ctx, `
		SELECT s.record, p.provider, p.digest
		FROM stripe s JOIN stripe_piece p ON p.space = s.space AND p.stripe = s.stripe
		WHERE s.space = $1 AND s.stripe = $2
		ORDER BY p.slot ASC
	`, args.Space, args.Stripe)
	if err != nil {
		return nil, fmt.Errorf("reading stripe: %w", err)
	}
	defer rows.Close()
	var specs []taskrunner.Spec
	for rows.Next() {
		var record []byte
		var providerStr, digestStr string
		if err := rows.Scan(&record, &providerStr, &digestStr); err != nil {
			return nil, fmt.Errorf("reading stripe: %w", err)
		}
		provider, err := did.Parse(providerStr)
		if err != nil {
			return nil, fmt.Errorf("parsing provider: %w", err)
		}
		digest, err := digestutil.Parse(digestStr)
		if err != nil {
			return nil, fmt.Errorf("parsing digest: %w", err)
		}
		var release bytes.Buffer
		if err := (&ReleaseArgs{
			Space:    args.Space,
			Provider: providerStr,
			Digest:   digest,
			Record:   record,
			Cause:    args.Cause,
		}).MarshalCBOR(&release); err != nil {
			return nil, fmt.Errorf("encoding release arguments: %w", err)
		}
		specs = append(specs, taskrunner.Spec{
			Queue:   taskqueue.SpaceNodePiece,
			Subject: taskqueue.SpaceNodePieceSubject(space, provider, digest),
			Action:  ActionRelease,
			Args:    release.Bytes(),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading stripe: %w", err)
	}
	// Removing a stripe the space does not hold, or no longer holds, is done.
	if len(specs) == 0 {
		return nil, nil
	}

	if _, err := ex.SubmitAll(ctx, specs); err != nil {
		return nil, fmt.Errorf("submitting releases: %w", err)
	}
	// The pieces go with the stripe.
	return nil, ex.Write(ctx, `DELETE FROM stripe WHERE space = $1 AND stripe = $2`, args.Space, args.Stripe)
}

// release is the [ActionRelease] handler. Its subject is the piece on its
// storage node for the space.
//
// A release whose claim something in the space still relies on does nothing:
// another stripe with the same piece on the node, or a blob with the same
// bytes there. Whatever removes that queues or sends a release of its own.
//
// For a stripe that was removed, the node is shown the /stripe/remove
// invocation as the cause, and the stripe record, which shows that the stripe
// the invocation names has the piece. For a stripe that failed, it is shown
// the /stripe/accept invocation and its failure receipt, and the /stripe/add
// the piece was allocated for. It releases the claim only if one of the
// accepts that task names made it, for an allocation made for that add. A node that
// cannot be reached is tried again. A node that refuses
// is not: nothing a later attempt sends would differ.
func (t *Tasks) release(ctx context.Context, ex *taskrunner.Exec, task taskrunner.Task) ([]byte, error) {
	var args ReleaseArgs
	if err := args.UnmarshalCBOR(bytes.NewReader(task.Args)); err != nil {
		return nil, taskrunner.Permanent(fmt.Errorf("decoding release arguments: %w", err))
	}
	space, err := did.Parse(args.Space)
	if err != nil {
		return nil, taskrunner.Permanent(fmt.Errorf("parsing space: %w", err))
	}
	provider, err := did.Parse(args.Provider)
	if err != nil {
		return nil, taskrunner.Permanent(fmt.Errorf("parsing provider: %w", err))
	}
	causeCt, err := container.Decode(args.Cause)
	if err != nil {
		return nil, taskrunner.Permanent(fmt.Errorf("decoding the cause: %w", err))
	}
	var cause ucan.Invocation
	var evidence []ucan.Invocation
	var options []invocation.Option
	for _, inv := range causeCt.Invocations() {
		switch inv.Command() {
		case stripecmds.Add.Command:
			evidence = append(evidence, inv)
		case stripecmds.Remove.Command:
			cause = inv
			options = []invocation.Option{invocation.WithMetadata(datamodel.Map{blobcmds.StripeRecordMetadataKey: args.Record})}
		case stripecmds.Accept.Command:
			cause = inv
		}
	}
	if cause == nil {
		return nil, taskrunner.Permanent(fmt.Errorf("the cause holds no %s or %s invocation", stripecmds.Remove.Command, stripecmds.Accept.Command))
	}
	log := t.log.With(zap.Stringer("space", space), zap.Stringer("provider", provider),
		zap.String("digest", digestutil.Format(args.Digest)))

	var relied bool
	if err := ex.DB().QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM stripe_piece WHERE space = $1 AND provider = $2 AND digest = $3)
	`, args.Space, args.Provider, digestutil.Format(args.Digest)).Scan(&relied); err != nil {
		return nil, fmt.Errorf("looking for a piece that relies on the claim: %w", err)
	}
	if relied {
		log.Debug("another stripe relies on the claim, not releasing")
		return nil, nil
	}
	// A stripe whose nodes are being asked to accept may rely on the claim
	// before it has a piece listed. Once its outcome is decided it has its
	// pieces, or releases of its own.
	if err := ex.DB().QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM stripe_pending_piece p JOIN stripe_pending s ON s.task = p.task
			WHERE s.space = $1 AND s.accepting AND s.outcome IS NULL AND p.provider = $2 AND p.digest = $3
		)
	`, args.Space, args.Provider, digestutil.Format(args.Digest)).Scan(&relied); err != nil {
		return nil, fmt.Errorf("looking for a piece being accepted that relies on the claim: %w", err)
	}
	if relied {
		log.Debug("a stripe being accepted relies on the claim, not releasing")
		return nil, nil
	}
	relied, err = t.blobReliesOn(ctx, space, provider, args.Digest)
	if err != nil {
		return nil, err
	}
	if relied {
		log.Debug("a blob relies on the claim, not releasing")
		return nil, nil
	}

	info, err := t.router.GetProviderInfo(ctx, provider)
	if err != nil {
		return nil, fmt.Errorf("getting storage provider info: %w", err)
	}
	client, err := t.nodes.Client(info.ID, info.Endpoint)
	if err != nil {
		return nil, fmt.Errorf("creating client: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, nodeTimeout)
	defer cancel()
	_, inv, rcpt, err := client.Release(ctx, &piriclient.ReleaseRequest{
		Space:         space,
		Digest:        args.Digest,
		Cause:         cause,
		CauseProofs:   causeCt.Delegations(),
		CauseReceipts: causeCt.Receipts(),
		CauseEvidence: evidence,
	}, ucanlib.NewContainerProofStore(info.Proofs), options...)
	if err != nil {
		var refusal edm.ErrorModel
		if errors.As(err, &refusal) {
			log.Error("storage node refused to release a stripe piece", zap.Error(err))
			return nil, taskrunner.Permanent(fmt.Errorf("executing release: %w", err))
		}
		return nil, fmt.Errorf("executing release: %w", err)
	}
	msg := container.New(container.WithInvocations(inv), container.WithReceipts(rcpt))
	if err := t.agent.Write(ctx, msg, agent.Index(msg)); err != nil {
		// The claim is released, and the node's receipt says so to whoever
		// asks it.
		log.Warn("failed to write agent message for a released stripe piece", zap.Error(err))
	}
	log.Debug("stripe piece released")
	return nil, nil
}

// blobReliesOn reports whether a blob listed in the space has the digest and
// is held by the provider, as its primary copy or as a replica. A blob whose
// primary node cannot be told is taken to be on the provider: a claim left in
// place can still be released, and one released in error cannot be restored.
func (t *Tasks) blobReliesOn(ctx context.Context, space, provider did.DID, digest multihash.Multihash) (bool, error) {
	reg, err := t.blobs.Get(ctx, space, digest)
	if errors.Is(err, blobregistry.ErrEntryNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("getting blob registration: %w", err)
	}
	primary, err := agent.BlobProvider(ctx, t.agent, reg.Cause)
	if err != nil {
		t.log.Warn("failed to tell which node holds a blob, leaving the claim it may rely on",
			zap.Stringer("space", space), zap.String("digest", digestutil.Format(digest)), zap.Error(err))
		return true, nil
	}
	if primary == provider {
		return true, nil
	}
	replicas, err := t.replicas.List(ctx, space, digest)
	if err != nil {
		return false, fmt.Errorf("listing replicas: %w", err)
	}
	for _, r := range replicas {
		if r.Provider == provider && r.Status != replica.Failed {
			return true, nil
		}
	}
	return false, nil
}

// addPiece is the [ActionAdd] handler. It does nothing itself: the task that
// runs it holds its subject until that task commits the piece's row.
func addPiece(context.Context, *taskrunner.Exec, taskrunner.Task) ([]byte, error) {
	return nil, nil
}
