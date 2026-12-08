package handlers

import (
	"bytes"
	"context"
	"fmt"

	accesscmds "github.com/fil-forge/libforge/commands/access"
	blobcmds "github.com/fil-forge/libforge/commands/blob"
	httpcmds "github.com/fil-forge/libforge/commands/http"
	stripecmds "github.com/fil-forge/libforge/commands/stripe"
	"github.com/fil-forge/sprue/pkg/provisioning"
	"github.com/fil-forge/sprue/pkg/routing"
	"github.com/fil-forge/sprue/pkg/store/agent"
	"github.com/fil-forge/sprue/pkg/stripetask"
	"github.com/fil-forge/ucantone/binding"
	"github.com/fil-forge/ucantone/errors"
	edm "github.com/fil-forge/ucantone/errors/datamodel"
	"github.com/fil-forge/ucantone/server"
	"github.com/fil-forge/ucantone/ucan"
	"github.com/fil-forge/ucantone/ucan/container"
	"github.com/fil-forge/ucantone/ucan/promise"
	"github.com/ipfs/go-cid"
	"go.uber.org/zap"
)

// NewStripeAddHandler stores a chunk of data in a space as a stripe: each
// slot's piece is allocated on a storage node chosen by the placement rule,
// without a digest, and the answer carries the put task of every slot and
// the /stripe/accept task that completes the stripe. The stripe is pending
// until that task has run.
func NewStripeAddHandler(provisioningSvc *provisioning.Service, agentStore agent.Store, allocator stripetask.Allocator, logger *zap.Logger) server.Route {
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

			// An add that has already run is answered with its first result.
			prior, err := agentStore.GetReceipt(ctx, cause)
			if err != nil && !errors.Is(err, agent.ErrReceiptNotFound) {
				log.Error("failed to check for a prior stripe add", zap.Error(err))
				return fmt.Errorf("checking for a prior stripe add: %w", err)
			}
			if err == nil {
				log.Debug("replaying stripe add")
				return replayStripeAdd(ctx, agentStore, prior, res, log)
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
			// finds the allocations of the first.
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
			addOK := stripecmds.AddOK{Site: promise.AwaitOK{Task: alloc.Accept}}
			if alloc.Message == nil {
				log.Debug("stripe add ran before, replaying it")
				return replayStripeAddOK(ctx, agentStore, &addOK, res, log)
			}
			res.SetMetadata(alloc.Message)
			return res.SetSuccess(&addOK)
		},
	)
}

// replayStripeAdd answers a /stripe/add with the result of an add that
// already ran: addRcpt's result, and for a success the /stripe/accept task
// it promises with the accept, put and allocate tasks of every slot. The receipts of
// the puts and of the accept are included when they exist.
func replayStripeAdd(ctx context.Context, agentStore agent.Store, addRcpt ucan.Receipt, res *binding.Response[*stripecmds.AddOK], log *zap.Logger) error {
	o, x := addRcpt.Out().Unpack()
	if addRcpt.Out().IsErr() {
		var model edm.ErrorModel
		if err := model.UnmarshalCBOR(bytes.NewReader(x)); err != nil {
			return fmt.Errorf("decoding replayed stripe add failure: %w", err)
		}
		return res.SetFailure(model)
	}
	var addOK stripecmds.AddOK
	if err := addOK.UnmarshalCBOR(bytes.NewReader(o)); err != nil {
		log.Error("failed to unmarshal add OK result", zap.Error(err))
		return fmt.Errorf("unmarshaling add OK result: %w", err)
	}
	return replayStripeAddOK(ctx, agentStore, &addOK, res, log)
}

// replayStripeAddOK answers a /stripe/add with the success of an add that
// already ran, and the tasks behind it as the agent store has them.
func replayStripeAddOK(ctx context.Context, agentStore agent.Store, addOK *stripecmds.AddOK, res *binding.Response[*stripecmds.AddOK], log *zap.Logger) error {
	accInv, err := agentStore.GetInvocation(ctx, addOK.Site.Task)
	if err != nil {
		log.Error("failed to get invocation for stripe accept", zap.Error(err))
		return fmt.Errorf("getting invocation for stripe accept: %w", err)
	}
	var accArgs stripecmds.AcceptArguments
	if err := accArgs.UnmarshalCBOR(bytes.NewReader(accInv.ArgumentsBytes())); err != nil {
		log.Error("failed to unmarshal stripe accept arguments", zap.Error(err))
		return fmt.Errorf("unmarshaling stripe accept arguments: %w", err)
	}

	invs := []ucan.Invocation{accInv}
	var rcpts []ucan.Receipt
	// The receipts the client may not have yet: its own puts are included so
	// the reply is whole, and the accept's once the task has run.
	optional := []cid.Cid{addOK.Site.Task}
	for slot, accept := range accArgs.Accept {
		log := log.With(zap.Int("slot", slot))
		slotInv, err := agentStore.GetInvocation(ctx, accept.Task)
		if err != nil {
			log.Error("failed to get invocation for the slot's accept", zap.Error(err))
			return fmt.Errorf("getting invocation for the slot's accept: %w", err)
		}
		var slotArgs blobcmds.AcceptArguments
		if err := slotArgs.UnmarshalCBOR(bytes.NewReader(slotInv.ArgumentsBytes())); err != nil {
			log.Error("failed to unmarshal the slot's accept arguments", zap.Error(err))
			return fmt.Errorf("unmarshaling the slot's accept arguments: %w", err)
		}
		put := slotArgs.Put
		putInv, err := agentStore.GetInvocation(ctx, put.Task)
		if err != nil {
			log.Error("failed to get invocation for HTTP PUT", zap.Error(err))
			return fmt.Errorf("getting invocation for HTTP PUT: %w", err)
		}
		var putArgs httpcmds.PutArguments
		if err := putArgs.UnmarshalCBOR(bytes.NewReader(putInv.ArgumentsBytes())); err != nil {
			log.Error("failed to unmarshal HTTP PUT arguments", zap.Error(err))
			return fmt.Errorf("unmarshaling HTTP PUT arguments: %w", err)
		}
		allocInv, err := agentStore.GetInvocation(ctx, putArgs.Destination.Task)
		if err != nil {
			log.Error("failed to get invocation for allocation", zap.Error(err))
			return fmt.Errorf("getting invocation for allocation: %w", err)
		}
		allocRcpt, err := agentStore.GetReceipt(ctx, putArgs.Destination.Task)
		if err != nil {
			log.Error("failed to get receipt for allocation", zap.Error(err))
			return fmt.Errorf("getting receipt for allocation: %w", err)
		}
		invs = append(invs, allocInv, putInv, slotInv)
		rcpts = append(rcpts, allocRcpt)
		optional = append(optional, put.Task)
	}
	for _, task := range optional {
		rcpt, err := agentStore.GetReceipt(ctx, task)
		if errors.Is(err, agent.ErrReceiptNotFound) {
			continue
		}
		if err != nil {
			log.Error("failed to get receipt", zap.Stringer("task", task), zap.Error(err))
			return fmt.Errorf("getting receipt for %s: %w", task, err)
		}
		rcpts = append(rcpts, rcpt)
	}

	res.SetMetadata(container.New(
		container.WithInvocations(invs...),
		container.WithReceipts(rcpts...),
	))
	return res.SetSuccess(addOK)
}
