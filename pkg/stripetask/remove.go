//go:build !codegen

package stripetask

import (
	"bytes"
	"context"
	"fmt"
	"sync"

	blobcmds "github.com/fil-forge/libforge/commands/blob"
	stripecmds "github.com/fil-forge/libforge/commands/stripe"
	"github.com/fil-forge/libforge/digestutil"
	"github.com/fil-forge/libforge/taskrunner"
	ucanlib "github.com/fil-forge/libforge/ucan"
	"github.com/fil-forge/sprue/pkg/piriclient"
	"github.com/fil-forge/sprue/pkg/store/agent"
	"github.com/fil-forge/ucantone/did"
	"github.com/fil-forge/ucantone/ipld/datamodel"
	"github.com/fil-forge/ucantone/ucan"
	"github.com/fil-forge/ucantone/ucan/container"
	"github.com/fil-forge/ucantone/ucan/invocation"
	"github.com/multiformats/go-multihash"
	"go.uber.org/zap"
)

// storedPiece is one slot of a stripe a space holds.
type storedPiece struct {
	provider did.DID
	digest   multihash.Multihash
}

// remove is the [ActionRemove] handler. Its subject is the stripe in its
// space.
//
// The release of a piece is best effort, as a blob's is: a node that cannot
// be reached is logged and skipped, and the stripe is removed all the same.
func (t *Tasks) remove(ctx context.Context, ex *taskrunner.Exec, task taskrunner.Task) ([]byte, error) {
	var args RemoveArgs
	if err := args.UnmarshalCBOR(bytes.NewReader(task.Args)); err != nil {
		return nil, fmt.Errorf("decoding remove arguments: %w", err)
	}
	space, err := did.Parse(args.Space)
	if err != nil {
		return nil, fmt.Errorf("parsing space: %w", err)
	}
	log := t.log.With(zap.Stringer("space", space), zap.String("stripe", args.Stripe))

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
	var record []byte
	var pieces []storedPiece
	for rows.Next() {
		var provider, digest string
		if err := rows.Scan(&record, &provider, &digest); err != nil {
			return nil, fmt.Errorf("reading stripe: %w", err)
		}
		var piece storedPiece
		if piece.provider, err = did.Parse(provider); err != nil {
			return nil, fmt.Errorf("parsing provider: %w", err)
		}
		if piece.digest, err = digestutil.Parse(digest); err != nil {
			return nil, fmt.Errorf("parsing digest: %w", err)
		}
		pieces = append(pieces, piece)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading stripe: %w", err)
	}
	// Removing a stripe the space does not hold, or no longer holds, is done.
	if len(pieces) == 0 {
		log.Debug("stripe not held by space, nothing to remove")
		return nil, nil
	}

	causeCt, err := container.Decode(args.Cause)
	if err != nil {
		return nil, fmt.Errorf("decoding the cause: %w", err)
	}
	var cause ucan.Invocation
	for _, inv := range causeCt.Invocations() {
		if inv.Command() == stripecmds.Remove.Command {
			cause = inv
		}
	}
	if cause == nil {
		return nil, fmt.Errorf("the cause holds no %s invocation", stripecmds.Remove.Command)
	}

	nodeCtx, cancel := context.WithTimeout(ctx, nodeTimeout)
	defer cancel()
	var wg sync.WaitGroup
	for slot, piece := range pieces {
		wg.Go(func() {
			if err := t.release(nodeCtx, space, piece, record, cause, causeCt.Delegations()); err != nil {
				log.Warn("failed to release stripe piece",
					zap.Int("slot", slot), zap.Stringer("provider", piece.provider), zap.Error(err))
			}
		})
	}
	wg.Wait()

	// The pieces go with the stripe.
	if err := ex.Write(ctx, `DELETE FROM stripe WHERE space = $1 AND stripe = $2`, args.Space, args.Stripe); err != nil {
		return nil, err
	}
	log.Debug("stripe removed")
	return nil, nil
}

// release asks a piece's storage node to release the space's claim on it.
// The node is shown the /stripe/remove invocation as the cause, and the
// stripe record, which shows the stripe that invocation names has the piece.
func (t *Tasks) release(ctx context.Context, space did.DID, piece storedPiece, record []byte, cause ucan.Invocation, proofs []ucan.Delegation) error {
	info, err := t.router.GetProviderInfo(ctx, piece.provider)
	if err != nil {
		return fmt.Errorf("getting storage provider info: %w", err)
	}
	client, err := t.nodes.Client(info.ID, info.Endpoint)
	if err != nil {
		return fmt.Errorf("creating client: %w", err)
	}
	_, inv, rcpt, err := client.Release(ctx, &piriclient.ReleaseRequest{
		Space:       space,
		Digest:      piece.digest,
		Cause:       cause,
		CauseProofs: proofs,
	}, ucanlib.NewContainerProofStore(info.Proofs),
		invocation.WithMetadata(datamodel.Map{blobcmds.StripeRecordMetadataKey: record}))
	if err != nil {
		return fmt.Errorf("executing release: %w", err)
	}
	msg := container.New(container.WithInvocations(inv), container.WithReceipts(rcpt))
	if err := t.agent.Write(ctx, msg, agent.Index(msg)); err != nil {
		return fmt.Errorf("writing agent message: %w", err)
	}
	return nil
}
