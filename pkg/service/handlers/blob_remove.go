package handlers

import (
	"context"
	"fmt"

	blobcmds "github.com/fil-forge/libforge/commands/blob"
	"github.com/fil-forge/libforge/digestutil"
	ucanlib "github.com/fil-forge/libforge/ucan"
	"github.com/fil-forge/sprue/pkg/piriclient"
	"github.com/fil-forge/sprue/pkg/routing"
	"github.com/fil-forge/sprue/pkg/store/agent"
	blobregistry "github.com/fil-forge/sprue/pkg/store/blob_registry"
	"github.com/fil-forge/sprue/pkg/store/replica"
	"github.com/fil-forge/sprue/pkg/store/stripe"
	"github.com/fil-forge/ucantone/binding"
	"github.com/fil-forge/ucantone/did"
	"github.com/fil-forge/ucantone/errors"
	"github.com/fil-forge/ucantone/server"
	"github.com/fil-forge/ucantone/ucan"
	"github.com/ipfs/go-cid"
	"github.com/multiformats/go-multihash"
	"go.uber.org/zap"
)

// NewBlobRemoveHandler removes a blob from a space: it deregisters the blob
// and forwards /blob/release to every storage node holding it (the primary
// provider recovered via the registration's receipt chain, plus replicas).
//
// Forwarding is best-effort: a node that cannot be reached is logged and
// skipped rather than failing the removal — piri's handler is idempotent and
// unclaimed allocations expire, so stragglers are reconciled by provider-side
// hygiene. Removing an unregistered blob is idempotent success.
func NewBlobRemoveHandler(router *routing.Service, nodeProvider piriclient.Provider, agentStore agent.Store, blobRegistry blobregistry.Store, replicaStore replica.Store, stripeStore stripe.Store, logger *zap.Logger) server.Route {
	log := logger.With(zap.Stringer("handler", blobcmds.Remove))
	return blobcmds.Remove.Route(
		func(req *binding.Request[*blobcmds.RemoveArguments], res *binding.Response[*blobcmds.RemoveOK]) error {
			args := req.Task().Arguments()
			space := req.Invocation().Subject()
			cause := req.Invocation().Task().Link()
			log := log.With(
				zap.Stringer("space", space),
				zap.String("blob", digestutil.Format(args.Digest)),
			)
			log.Debug("removing blob")

			reg, err := blobRegistry.Get(req.Context(), space, args.Digest)
			if err != nil {
				if errors.Is(err, blobregistry.ErrEntryNotFound) {
					log.Debug("blob not registered in space, nothing to remove")
					return res.SetSuccess(&blobcmds.RemoveOK{})
				}
				log.Error("failed to get blob registration", zap.Error(err))
				return fmt.Errorf("getting blob registration: %w", err)
			}

			// Collect every provider holding the blob for this space: the
			// primary (recovered from the registration's receipt chain) and
			// any replicas.
			providers := map[did.DID]struct{}{}
			primary, err := agent.BlobProvider(req.Context(), agentStore, reg.Cause)
			if err != nil {
				log.Warn("failed to recover primary provider from receipt chain", zap.Error(err))
			} else {
				providers[primary] = struct{}{}
			}
			replicas, err := replicaStore.List(req.Context(), space, args.Digest)
			if err != nil {
				log.Warn("failed to list replicas", zap.Error(err))
			}
			for _, r := range replicas {
				if r.Status == replica.Failed {
					continue
				}
				providers[r.Provider] = struct{}{}
			}

			// Forward the removal to each provider (best-effort), then
			// deregister. Deregistering last keeps the registration — and
			// with it the receipt chain to the primary — available for a
			// retry if every forward fails.
			causeProofs := containerDelegations(req.Metadata(), req.Invocation().Proofs())
			for provider := range providers {
				// A node keeps one claim for a digest in a space, and a
				// piece of one of the space's stripes may rely on it. The
				// claim then stays until the stripe is removed.
				held, err := stripeStore.HoldsPiece(req.Context(), space, provider, args.Digest)
				if err != nil {
					// The blob stays registered, so the removal can be sent
					// again: nothing else would release this claim later.
					log.Error("failed to check for a stripe piece",
						zap.Stringer("provider", provider), zap.Error(err))
					return fmt.Errorf("checking for a stripe piece: %w", err)
				}
				if held {
					log.Debug("a stripe piece relies on the provider's claim, not releasing",
						zap.Stringer("provider", provider))
					continue
				}
				if err := forwardBlobRelease(req.Context(), router, nodeProvider, agentStore, provider, space, args.Digest, req.Invocation(), causeProofs); err != nil {
					log.Warn("failed to forward blob release to provider",
						zap.Stringer("provider", provider), zap.Error(err))
				}
			}

			// Another invocation for the same blob, e.g. a duplicate in the same
			// batch, may have deregistered it after we checked.
			err = blobRegistry.Deregister(req.Context(), space, args.Digest, cause)
			if err != nil && !errors.Is(err, blobregistry.ErrEntryNotFound) {
				log.Error("failed to deregister blob", zap.Error(err))
				return fmt.Errorf("deregistering blob: %w", err)
			}

			return res.SetSuccess(&blobcmds.RemoveOK{})
		},
	)
}

// forwardBlobRelease sends /blob/release {space, digest, cause} to a single
// provider and records the exchanged invocation + receipt in the agent store.
// The cause is the /blob/remove invocation the release translates; it travels
// in the request container (along with its proofs) so the node can verify the
// release originates from the space.
func forwardBlobRelease(
	ctx context.Context,
	router *routing.Service,
	nodeProvider piriclient.Provider,
	agentStore agent.Store,
	provider did.DID,
	space did.DID,
	digest multihash.Multihash,
	cause ucan.Invocation,
	causeProofs []ucan.Delegation,
) error {
	info, err := router.GetProviderInfo(ctx, provider)
	if err != nil {
		return fmt.Errorf("getting provider info: %w", err)
	}
	client, err := nodeProvider.Client(info.ID, info.Endpoint)
	if err != nil {
		return fmt.Errorf("creating piri client: %w", err)
	}

	// The proof chain for /blob/release comes from the proofs the provider
	// granted the upload service at registration.
	proofStore := ucanlib.NewContainerProofStore(info.Proofs)
	_, inv, rcpt, err := client.Release(ctx, &piriclient.ReleaseRequest{
		Space:       space,
		Digest:      digest,
		Cause:       cause,
		CauseProofs: causeProofs,
	}, proofStore)
	if err != nil {
		return fmt.Errorf("executing release on provider: %w", err)
	}

	if err := writeAgentMessage(ctx, agentStore, []ucan.Invocation{inv}, []ucan.Receipt{rcpt}); err != nil {
		return fmt.Errorf("writing agent message: %w", err)
	}
	return nil
}

// containerDelegations resolves delegation links against a request container,
// skipping any that are absent. An invocation's proof chain arrives in the
// same container as the invocation itself, so this recovers the delegations
// needed to forward it elsewhere.
func containerDelegations(meta ucan.Container, links []cid.Cid) []ucan.Delegation {
	if meta == nil {
		return nil
	}
	var dlgs []ucan.Delegation
	for _, link := range links {
		if d, ok := meta.Delegation(link); ok {
			dlgs = append(dlgs, d)
		}
	}
	return dlgs
}
