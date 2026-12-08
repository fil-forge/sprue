package handlers

import (
	"bytes"
	"context"
	"fmt"
	"time"

	accesscmds "github.com/fil-forge/libforge/commands/access"
	blobcmds "github.com/fil-forge/libforge/commands/blob"
	httpcmds "github.com/fil-forge/libforge/commands/http"
	stripecmds "github.com/fil-forge/libforge/commands/stripe"
	"github.com/fil-forge/libforge/identity"
	"github.com/fil-forge/sprue/pkg/piriclient"
	"github.com/fil-forge/sprue/pkg/provisioning"
	"github.com/fil-forge/sprue/pkg/routing"
	"github.com/fil-forge/sprue/pkg/store/agent"
	"github.com/fil-forge/sprue/pkg/store/stripe"
	"github.com/fil-forge/sprue/pkg/stripetask"
	"github.com/fil-forge/ucantone/binding"
	"github.com/fil-forge/ucantone/errors"
	edm "github.com/fil-forge/ucantone/errors/datamodel"
	"github.com/fil-forge/ucantone/server"
	"github.com/fil-forge/ucantone/ucan"
	"github.com/fil-forge/ucantone/ucan/container"
	"github.com/fil-forge/ucantone/ucan/invocation"
	"github.com/fil-forge/ucantone/ucan/promise"
	"github.com/ipfs/go-cid"
	"go.uber.org/zap"
)

const (
	// stripeAcceptGrace is how long past the expiry of its last allocation a
	// pending stripe is kept, for accepts in flight.
	stripeAcceptGrace = 5 * time.Minute
	// stripeReplayWait is how long an add waits for the result of the same
	// invocation running beside it, which it checks for every
	// stripeReplayPoll.
	stripeReplayWait = 2 * time.Second
	stripeReplayPoll = 50 * time.Millisecond
)

// NewStripeAddHandler stores a chunk of data in a space as a stripe: it
// chooses a storage node for each slot by the placement rule, allocates each
// slot's piece on its node without a digest, and answers with the put task
// of every slot and the /stripe/accept task that completes the stripe. The
// stripe is pending until that task has run.
func NewStripeAddHandler(id identity.Identity, provisioningSvc *provisioning.Service, router *routing.Service, nodeProvider piriclient.Provider, agentStore agent.Store, stripeStore stripe.Store, expirer stripetask.Expirer, logger *zap.Logger) server.Route {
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

			// An add that has already run is answered with its first result:
			// a second set of allocations for the same task would share its
			// /http/put key and orphan the first.
			prior, err := agentStore.GetReceipt(ctx, cause)
			if err != nil && !errors.Is(err, agent.ErrReceiptNotFound) {
				log.Error("failed to check for a prior stripe add", zap.Error(err))
				return fmt.Errorf("checking for a prior stripe add: %w", err)
			}
			if err == nil {
				log.Debug("replaying stripe add")
				return replayStripeAdd(ctx, agentStore, prior, res, log)
			}

			pieces, perDomain, err := stripetask.Pieces(args)
			if err != nil {
				var named errors.Named
				if errors.As(err, &named) {
					return res.SetFailure(err)
				}
				return err
			}

			slots, err := stripetask.Allocate(ctx, router, nodeProvider, agentStore, space, pieces, perDomain, cause, log)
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

			pending := stripe.Pending{Task: cause, Space: space, Scheme: args.Scheme, Size: args.Size}
			var expires int64
			var invs []ucan.Invocation
			var rcpts []ucan.Receipt
			puts := make([]promise.AwaitOK, 0, len(slots))
			for i, slot := range slots {
				log := log.With(zap.Int("slot", i), zap.Stringer("provider", slot.Provider.ID))
				putInv, _, err := genPut(pieces[i], cause, slot.Inv, slot.OK, log)
				if err != nil {
					log.Error("failed to generate put invocation", zap.Error(err))
					stripetask.RejectSlots(ctx, nodeProvider, agentStore, slots, log)
					return fmt.Errorf("generating put invocation: %w", err)
				}
				invs = append(invs, slot.Inv, putInv)
				rcpts = append(rcpts, slot.Rcpt)
				puts = append(puts, promise.AwaitOK{Task: putInv.Task().Link()})
				pending.Pieces = append(pending.Pieces, stripe.Piece{Provider: slot.Provider.ID, Allocation: slot.Inv.Task().Link()})
				expires = max(expires, slot.OK.Address.Expires)
			}

			// The upload service runs this task itself, once every put is
			// concluded. The puts make it unique to this add, so it needs no
			// nonce.
			accInv, err := stripecmds.Accept.Invoke(id, id.DID(),
				&stripecmds.AcceptArguments{Space: space, Put: puts},
				invocation.WithAudience(id.DID()), invocation.WithNoNonce())
			if err != nil {
				log.Error("failed to create stripe accept invocation", zap.Error(err))
				stripetask.RejectSlots(ctx, nodeProvider, agentStore, slots, log)
				return fmt.Errorf("creating stripe accept invocation: %w", err)
			}
			invs = append(invs, accInv)

			// The stripe is given up on once no allocation can still take its
			// piece. Its deadline is arranged before the stripe is stored, so
			// that no pending stripe is without one.
			pending.Accept = accInv.Task().Link()
			pending.Deadline = time.Unix(expires, 0).Add(stripeAcceptGrace)
			if err := expirer.ExpireAt(ctx, cause, pending.Deadline); err != nil {
				log.Error("failed to arrange the stripe's deadline", zap.Error(err))
				stripetask.RejectSlots(ctx, nodeProvider, agentStore, slots, log)
				return fmt.Errorf("arranging the stripe's deadline: %w", err)
			}
			if err := stripeStore.AddPending(ctx, pending); err != nil {
				stripetask.RejectSlots(ctx, nodeProvider, agentStore, slots, log)
				if errors.Is(err, stripe.ErrPendingExists) {
					// The same invocation ran beside this one and got there
					// first. Its result is the answer, once it is recorded.
					log.Debug("stripe add ran twice at once, replaying the other")
					prior, err := awaitReceipt(ctx, agentStore, cause, stripeReplayWait)
					if err != nil {
						log.Error("failed to get the result of a stripe add that ran at the same time", zap.Error(err))
						return fmt.Errorf("getting the result of a stripe add that ran at the same time: %w", err)
					}
					return replayStripeAdd(ctx, agentStore, prior, res, log)
				}
				log.Error("failed to store pending stripe", zap.Error(err))
				return fmt.Errorf("storing pending stripe: %w", err)
			}

			res.SetMetadata(container.New(
				container.WithInvocations(invs...),
				container.WithReceipts(rcpts...),
			))
			return res.SetSuccess(&stripecmds.AddOK{Site: promise.AwaitOK{Task: accInv.Task().Link()}})
		},
	)
}

// awaitReceipt returns the receipt of a task, waiting up to wait for one to
// be recorded.
func awaitReceipt(ctx context.Context, agentStore agent.Store, task cid.Cid, wait time.Duration) (ucan.Receipt, error) {
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	ticker := time.NewTicker(stripeReplayPoll)
	defer ticker.Stop()
	for {
		rcpt, err := agentStore.GetReceipt(ctx, task)
		if err == nil || !errors.Is(err, agent.ErrReceiptNotFound) {
			return rcpt, err
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-ticker.C:
		}
	}
}

// replayStripeAdd answers a /stripe/add with the result of an add that
// already ran: addRcpt's result, and for a success the /stripe/accept task
// it promises with the put and allocate tasks of every slot. The receipts of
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
	for slot, put := range accArgs.Put {
		log := log.With(zap.Int("slot", slot))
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
		invs = append(invs, allocInv, putInv)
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
	return res.SetSuccess(&addOK)
}
