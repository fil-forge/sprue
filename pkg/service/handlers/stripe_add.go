package handlers

import (
	"bytes"
	"context"
	"fmt"
	"sync"
	"time"

	accesscmds "github.com/fil-forge/libforge/commands/access"
	blobcmds "github.com/fil-forge/libforge/commands/blob"
	httpcmds "github.com/fil-forge/libforge/commands/http"
	stripecmds "github.com/fil-forge/libforge/commands/stripe"
	"github.com/fil-forge/libforge/erasure"
	"github.com/fil-forge/libforge/identity"
	ucanlib "github.com/fil-forge/libforge/ucan"
	"github.com/fil-forge/sprue/pkg/piriclient"
	"github.com/fil-forge/sprue/pkg/provisioning"
	"github.com/fil-forge/sprue/pkg/routing"
	"github.com/fil-forge/sprue/pkg/store/agent"
	"github.com/fil-forge/sprue/pkg/store/stripe"
	"github.com/fil-forge/sprue/pkg/stripetask"
	"github.com/fil-forge/ucantone/binding"
	"github.com/fil-forge/ucantone/did"
	"github.com/fil-forge/ucantone/errors"
	edm "github.com/fil-forge/ucantone/errors/datamodel"
	"github.com/fil-forge/ucantone/ipld/datamodel"
	"github.com/fil-forge/ucantone/server"
	"github.com/fil-forge/ucantone/ucan"
	"github.com/fil-forge/ucantone/ucan/container"
	"github.com/fil-forge/ucantone/ucan/invocation"
	"github.com/fil-forge/ucantone/ucan/promise"
	"github.com/ipfs/go-cid"
	"github.com/multiformats/go-multihash"
	"go.uber.org/zap"
)

const (
	// maxCopies is the most copies a copies stripe may have, so that no
	// stripe has more slots than a Reed-Solomon stripe can.
	maxCopies = erasure.MaxSlots
	// stripeAllocateTimeout is how long one storage node has to answer a
	// stripe's allocation before another node is tried in its place.
	stripeAllocateTimeout = 30 * time.Second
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

			pieces, perDomain, err := stripePieces(args)
			if err != nil {
				var named errors.Named
				if errors.As(err, &named) {
					return res.SetFailure(err)
				}
				return err
			}

			slots, err := allocateStripe(ctx, router, nodeProvider, agentStore, space, pieces, perDomain, cause, log)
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
				log := log.With(zap.Int("slot", i), zap.Stringer("provider", slot.provider.ID))
				putInv, _, err := genPut(pieces[i], cause, slot.inv, slot.ok, log)
				if err != nil {
					log.Error("failed to generate put invocation", zap.Error(err))
					rejectStripeSlots(ctx, nodeProvider, agentStore, slots, log)
					return fmt.Errorf("generating put invocation: %w", err)
				}
				invs = append(invs, slot.inv, putInv)
				rcpts = append(rcpts, slot.rcpt)
				puts = append(puts, promise.AwaitOK{Task: putInv.Task().Link()})
				pending.Pieces = append(pending.Pieces, stripe.Piece{Provider: slot.provider.ID, Allocation: slot.inv.Task().Link()})
				expires = max(expires, slot.ok.Address.Expires)
			}

			// The upload service runs this task itself, once every put is
			// concluded. The puts make it unique to this add, so it needs no
			// nonce.
			accInv, err := stripecmds.Accept.Invoke(id, id.DID(),
				&stripecmds.AcceptArguments{Space: space, Put: puts},
				invocation.WithAudience(id.DID()), invocation.WithNoNonce())
			if err != nil {
				log.Error("failed to create stripe accept invocation", zap.Error(err))
				rejectStripeSlots(ctx, nodeProvider, agentStore, slots, log)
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
				rejectStripeSlots(ctx, nodeProvider, agentStore, slots, log)
				return fmt.Errorf("arranging the stripe's deadline: %w", err)
			}
			if err := stripeStore.AddPending(ctx, pending); err != nil {
				rejectStripeSlots(ctx, nodeProvider, agentStore, slots, log)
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

// stripePieces checks the arguments of a /stripe/add and returns the piece
// each slot's node is to allocate, in slot order, and the most pieces of the
// stripe a failure domain may hold. A failure of the arguments is a named
// error.
func stripePieces(args *stripecmds.AddArguments) ([]blobcmds.BlobSpec, int, error) {
	var sizes []uint64
	var perDomain int
	switch {
	case args.Scheme.ReedSolomon != nil:
		rs := args.Scheme.ReedSolomon
		layout, err := erasure.NewLayout(args.Size, rs.K, rs.M, rs.CellSize)
		switch {
		case errors.Is(err, erasure.ErrInvalidScheme):
			return nil, 0, errors.New(stripecmds.InvalidSchemeErrorName,
				"k, m and the cell size must be at least 1, and k + m at most %d", erasure.MaxSlots)
		case errors.Is(err, erasure.ErrInvalidSize):
			return nil, 0, errors.New(stripecmds.InvalidSizeErrorName,
				"%d bytes is too short to give each of %d data pieces a byte", args.Size, rs.K)
		case err != nil:
			return nil, 0, fmt.Errorf("laying out stripe: %w", err)
		}
		for slot := range layout.K() + layout.M() {
			sizes = append(sizes, layout.PieceSize(slot))
		}
		// Losing a domain must leave k pieces.
		perDomain = layout.M()
	case args.Scheme.Copies != nil:
		copies := args.Scheme.Copies.Copies
		if copies < 1 || copies > maxCopies {
			return nil, 0, errors.New(stripecmds.InvalidSchemeErrorName,
				"copies must be at least 1 and at most %d", maxCopies)
		}
		if args.Size == 0 {
			return nil, 0, errors.New(stripecmds.InvalidSizeErrorName, "size must be at least 1")
		}
		for range copies {
			sizes = append(sizes, args.Size)
		}
		perDomain = 1
	default:
		return nil, 0, errors.New(stripecmds.UnsupportedSchemeErrorName, "scheme is not supported")
	}

	pieces := make([]blobcmds.BlobSpec, 0, len(sizes))
	for _, size := range sizes {
		if size > blobcmds.MaxBlobSize {
			return nil, 0, errors.New(stripecmds.PieceTooLargeErrorName,
				"a piece of %d bytes is larger than the %d a storage node accepts", size, uint64(blobcmds.MaxBlobSize))
		}
		pieces = append(pieces, blobcmds.SpecFromDigestCode(args.DigestCode, size))
	}
	if args.DigestCode != multihash.SHA2_256 {
		return nil, 0, blobcmds.ErrUnsupportedDigestCode
	}
	return pieces, perDomain, nil
}

// stripeSlotMetadataKey is the key in the metadata of a /blob/allocate
// invocation that marks the allocation as a piece of a stripe. Its value is
// the piece's slot.
const stripeSlotMetadataKey = "stripe"

// stripeSlotOf returns the slot an allocation was made for, and false for an
// allocation that is not a piece of a stripe.
func stripeSlotOf(allocInv ucan.Invocation) (uint64, bool) {
	raw := allocInv.MetadataBytes()
	if len(raw) == 0 {
		return 0, false
	}
	var meta datamodel.Map
	if err := meta.UnmarshalCBOR(bytes.NewReader(raw)); err != nil {
		return 0, false
	}
	switch slot := meta[stripeSlotMetadataKey].(type) {
	case int64:
		if slot >= 0 {
			return uint64(slot), true
		}
	case uint64:
		return slot, true
	}
	return 0, false
}

// stripeSlot is the allocation of one slot's piece on its storage node.
type stripeSlot struct {
	provider routing.StorageProviderInfo
	inv      ucan.Invocation
	rcpt     ucan.Receipt
	ok       blobcmds.AllocateOK
}

// allocateStripe allocates each of a stripe's pieces on a storage node chosen
// by the placement rule, and returns the allocations in slot order.
//
// The slots are allocated together. A node that fails its allocation is left
// out, the slots that succeeded keep their nodes, and nodes are chosen for
// the failed slots alone, until every slot is allocated or the nodes left
// cannot hold the stripe. When it fails, the allocations that were made are
// rejected, so their nodes do not hold room for a stripe that will not come.
func allocateStripe(
	ctx context.Context,
	router *routing.Service,
	nodeProvider piriclient.Provider,
	agentStore agent.Store,
	space did.DID,
	pieces []blobcmds.BlobSpec,
	perDomain int,
	cause cid.Cid,
	log *zap.Logger,
) ([]stripeSlot, error) {
	slots := make([]*stripeSlot, len(pieces))
	var exclusions []did.DID
	// unsupported records that a node refused the digest code, and allocated
	// that a node took a piece. Once the nodes run out, the refusal is the
	// answer only if no node showed it supports the code.
	unsupported, allocated := false, false
	for {
		var missing []int
		var placed []did.DID
		for i, slot := range slots {
			if slot == nil {
				missing = append(missing, i)
			} else {
				placed = append(placed, slot.provider.ID)
			}
		}
		if len(missing) == 0 {
			break
		}

		nodes, err := router.SelectStripeProviders(ctx, space, len(pieces), perDomain,
			routing.WithPlaced(placed...), routing.WithExclusions(exclusions...))
		if err != nil {
			var made []stripeSlot
			for _, slot := range slots {
				if slot != nil {
					made = append(made, *slot)
				}
			}
			rejectStripeSlots(ctx, nodeProvider, agentStore, made, log)
			if unsupported && !allocated && errors.Is(err, routing.ErrCandidateUnavailable) {
				log.Warn("no storage node supports the digest code")
				return nil, blobcmds.ErrUnsupportedDigestCode
			}
			return nil, err
		}

		errs := make([]error, len(missing))
		var wg sync.WaitGroup
		for j, i := range missing {
			wg.Go(func() {
				slots[i], errs[j] = allocateStripeSlot(ctx, nodeProvider, agentStore, nodes[j], space, i, pieces[i], cause, log)
			})
		}
		wg.Wait()
		for j, i := range missing {
			if errs[j] == nil {
				allocated = true
				continue
			}
			log.Warn("failed to allocate stripe piece",
				zap.Int("slot", i), zap.Stringer("candidate", nodes[j].ID), zap.Error(errs[j]))
			if hasErrorName(errs[j], blobcmds.UnsupportedDigestCodeErrorName) {
				unsupported = true
			}
			slots[i] = nil
			exclusions = append(exclusions, nodes[j].ID)
		}
	}

	out := make([]stripeSlot, len(slots))
	for i, slot := range slots {
		out[i] = *slot
	}
	return out, nil
}

// allocateStripeSlot allocates one piece on a storage node and records the
// exchanged invocation and receipt in the agent store.
func allocateStripeSlot(
	ctx context.Context,
	nodeProvider piriclient.Provider,
	agentStore agent.Store,
	node routing.StorageProviderInfo,
	space did.DID,
	slot int,
	piece blobcmds.BlobSpec,
	cause cid.Cid,
	log *zap.Logger,
) (*stripeSlot, error) {
	client, err := nodeProvider.Client(node.ID, node.Endpoint)
	if err != nil {
		return nil, fmt.Errorf("creating piri client: %w", err)
	}

	ctx, cancel := context.WithTimeout(ctx, stripeAllocateTimeout)
	defer cancel()
	// The proof chain for `/blob/allocate` comes from the proofs the node
	// granted the upload service at registration.
	proofStore := ucanlib.NewContainerProofStore(node.Proofs)
	ok, inv, rcpt, err := client.Allocate(ctx, &piriclient.AllocateRequest{
		Space: space,
		Blob:  piece,
		Cause: cause,
	}, proofStore,
		// The mark tells the conclusion of the slot's /http/put that the
		// allocation is a stripe's piece and not a blob of the space.
		invocation.WithMetadata(datamodel.Map{stripeSlotMetadataKey: int64(slot)}))
	if err != nil {
		return nil, err
	}
	// A piece is always sent: the node cannot hold bytes it has no digest for.
	if ok.Address == nil {
		return nil, fmt.Errorf("allocation has no address to send the piece to")
	}
	made := stripeSlot{provider: node, inv: inv, rcpt: rcpt, ok: *ok}
	if err := writeAgentMessage(ctx, agentStore, []ucan.Invocation{inv}, []ucan.Receipt{rcpt}); err != nil {
		// The node made the allocation, and nothing else will know of it.
		rejectStripeSlots(ctx, nodeProvider, agentStore, []stripeSlot{made}, log)
		return nil, fmt.Errorf("writing agent message: %w", err)
	}
	return &made, nil
}

// rejectStripeSlots asks each slot's storage node to drop its allocation, for
// a stripe that is not going to be stored. A node that cannot be reached is
// logged and skipped: its allocation expires on its own.
func rejectStripeSlots(ctx context.Context, nodeProvider piriclient.Provider, agentStore agent.Store, slots []stripeSlot, log *zap.Logger) {
	// The request may be ending because its context did.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), stripeAllocateTimeout)
	defer cancel()
	var wg sync.WaitGroup
	for _, slot := range slots {
		wg.Go(func() {
			log := log.With(zap.Stringer("provider", slot.provider.ID), zap.Stringer("allocation", slot.inv.Task().Link()))
			client, err := nodeProvider.Client(slot.provider.ID, slot.provider.Endpoint)
			if err != nil {
				log.Warn("failed to create piri client to reject stripe allocation", zap.Error(err))
				return
			}
			proofStore := ucanlib.NewContainerProofStore(slot.provider.Proofs)
			_, inv, rcpt, err := client.Reject(ctx, &blobcmds.RejectArguments{Allocation: slot.inv.Task().Link()}, proofStore)
			if err != nil {
				log.Warn("failed to reject stripe allocation", zap.Error(err))
				return
			}
			if err := writeAgentMessage(ctx, agentStore, []ucan.Invocation{inv}, []ucan.Receipt{rcpt}); err != nil {
				log.Warn("failed to write agent message for rejected stripe allocation", zap.Error(err))
			}
		})
	}
	wg.Wait()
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
