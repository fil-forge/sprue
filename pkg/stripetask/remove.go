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
	"github.com/fil-forge/sprue/pkg/taskqueue"
	"github.com/fil-forge/ucantone/did"
	edm "github.com/fil-forge/ucantone/errors/datamodel"
	"github.com/fil-forge/ucantone/ipld/datamodel"
	"github.com/fil-forge/ucantone/ucan"
	"github.com/fil-forge/ucantone/ucan/container"
	"github.com/fil-forge/ucantone/ucan/invocation"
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
			Queue:   taskqueue.SpacePiece,
			Subject: taskqueue.SpacePieceSubject(space, provider, digest),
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
// The node is shown the /stripe/remove invocation as the cause, and the
// stripe record, which shows that the stripe the invocation names has the
// piece. A node that cannot be reached is tried again. A node that refuses
// is not: nothing a later attempt sends would differ.
func (t *Tasks) release(ctx context.Context, _ *taskrunner.Exec, task taskrunner.Task) ([]byte, error) {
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
	for _, inv := range causeCt.Invocations() {
		if inv.Command() == stripecmds.Remove.Command {
			cause = inv
		}
	}
	if cause == nil {
		return nil, taskrunner.Permanent(fmt.Errorf("the cause holds no %s invocation", stripecmds.Remove.Command))
	}
	log := t.log.With(zap.Stringer("space", space), zap.Stringer("provider", provider),
		zap.String("digest", digestutil.Format(args.Digest)))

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
		Space:       space,
		Digest:      args.Digest,
		Cause:       cause,
		CauseProofs: causeCt.Delegations(),
	}, ucanlib.NewContainerProofStore(info.Proofs),
		invocation.WithMetadata(datamodel.Map{blobcmds.StripeRecordMetadataKey: args.Record}))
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
