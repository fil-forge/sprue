package handlers

import (
	"fmt"

	stripecmds "github.com/fil-forge/libforge/commands/stripe"
	"github.com/fil-forge/sprue/pkg/stripetask"
	"github.com/fil-forge/ucantone/binding"
	"github.com/fil-forge/ucantone/server"
	"go.uber.org/zap"
)

// NewStripeRemoveHandler removes a stripe from a space: the stripe record
// and placement are deleted, and each piece's storage node is asked to
// release the space's claim on it.
//
// Removing a stripe the space does not hold succeeds. A success is final:
// afterwards the space does not hold the stripe.
func NewStripeRemoveHandler(remover stripetask.Remover, logger *zap.Logger) server.Route {
	log := logger.With(zap.Stringer("handler", stripecmds.Remove))
	return stripecmds.Remove.Route(
		func(req *binding.Request[*stripecmds.RemoveArguments], res *binding.Response[*stripecmds.RemoveOK]) error {
			args := req.Task().Arguments()
			space := req.Invocation().Subject()
			log := log.With(zap.Stringer("space", space), zap.Stringer("stripe", args.Stripe))
			log.Debug("removing stripe")

			// The storage nodes check that the removal comes from the space,
			// so the invocation travels to them with its proofs.
			proofs := containerDelegations(req.Metadata(), req.Invocation().Proofs())
			if err := remover.Remove(req.Context(), space, args.Stripe, req.Invocation(), proofs); err != nil {
				log.Error("failed to remove stripe", zap.Error(err))
				return fmt.Errorf("removing stripe: %w", err)
			}
			return res.SetSuccess(&stripecmds.RemoveOK{})
		},
	)
}
