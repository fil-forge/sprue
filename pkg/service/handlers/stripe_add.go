package handlers

import (
	"fmt"
	"time"

	accesscmds "github.com/fil-forge/libforge/commands/access"
	blobcmds "github.com/fil-forge/libforge/commands/blob"
	stripecmds "github.com/fil-forge/libforge/commands/stripe"
	"github.com/fil-forge/sprue/pkg/provisioning"
	"github.com/fil-forge/sprue/pkg/routing"
	"github.com/fil-forge/sprue/pkg/stripetask"
	"github.com/fil-forge/ucantone/binding"
	"github.com/fil-forge/ucantone/errors"
	"github.com/fil-forge/ucantone/server"
	"github.com/fil-forge/ucantone/ucan/promise"
	"go.uber.org/zap"
)

// NewStripeAddHandler stores a chunk of data in a space as a stripe: each
// slot's piece is allocated on a storage node chosen by the placement rule,
// without a digest, and the answer carries the put task of every slot and
// the /stripe/accept task that completes the stripe. The stripe is pending
// until that task has run.
func NewStripeAddHandler(provisioningSvc *provisioning.Service, allocator stripetask.Allocator, logger *zap.Logger) server.Route {
	log := logger.With(zap.Stringer("handler", stripecmds.Add))
	return stripecmds.Add.Route(
		func(req *binding.Request[*stripecmds.AddArguments], res *binding.Response[*stripecmds.AddOK]) error {
			ctx := req.Context()
			args := req.Task().Arguments()
			space := req.Invocation().Subject()
			cause := req.Invocation().Task().Link()
			log := log.With(
				zap.Stringer("space", space),
				zap.Stringer("cause", cause),
				zap.String("scheme", args.Scheme.Key()),
				zap.Uint64("size", args.Size),
			)
			log.Debug("adding stripe")

			// Nothing is done for a space that is not provisioned.
			providers, err := provisioningSvc.ListServiceProviders(ctx, space)
			if err != nil {
				log.Error("failed to list service providers", zap.Error(err))
				return fmt.Errorf("listing service providers: %w", err)
			}
			if len(providers) == 0 {
				return res.SetFailure(errors.New(accesscmds.InsufficientStorageErrorName, "space has no storage provider"))
			}

			// Every /http/put of the stripe is signed with a key derived from
			// this task's link. Without a nonce, two stripes of the same size
			// and scheme in a space would be the same task.
			if len(req.Invocation().Nonce()) == 0 {
				return res.SetFailure(errors.New(stripecmds.MissingNonceErrorName,
					"a %s must carry a nonce", stripecmds.Add.Command))
			}

			// The invocation can be delivered again until it expires, and
			// the stripe's rows are kept that long to answer it.
			if err := stripetask.CheckAddExpiry(req.Invocation().Expiration(), time.Now()); err != nil {
				return res.SetFailure(err)
			}

			if _, _, err := stripetask.Pieces(args); err != nil {
				var named errors.Named
				if errors.As(err, &named) {
					return res.SetFailure(err)
				}
				return err
			}

			// The stripe is allocated in its turn on the stripe's queue, so
			// the same invocation delivered again, even at the same moment,
			// finds the allocations of the first and is answered with them.
			proofs := containerDelegations(req.Metadata(), req.Invocation().Proofs())
			alloc, err := allocator.Allocate(ctx, req.Invocation(), proofs, space, args)
			if err != nil {
				for _, failure := range []error{
					routing.ErrNoRoutingPolicy,
					routing.ErrInsufficientFailureDomains,
					routing.ErrCandidateUnavailable,
					blobcmds.ErrUnsupportedDigestCode,
				} {
					if errors.Is(err, failure) {
						return res.SetFailure(failure)
					}
				}
				log.Error("allocation failed", zap.Error(err))
				return fmt.Errorf("allocating stripe: %w", err)
			}
			res.SetMetadata(alloc.Message)
			return res.SetSuccess(&stripecmds.AddOK{Site: promise.AwaitOK{Task: alloc.Accept}})
		},
	)
}
