package handlers

import (
	"bytes"
	"context"
	"fmt"
	"sync"
	"time"

	accesscmds "github.com/fil-forge/libforge/commands/access"
	blobcmds "github.com/fil-forge/libforge/commands/blob"
	stripecmds "github.com/fil-forge/libforge/commands/stripe"
	"github.com/fil-forge/libforge/erasure"
	"github.com/fil-forge/libforge/identity"
	ucanlib "github.com/fil-forge/libforge/ucan"
	"github.com/fil-forge/sprue/pkg/piriclient"
	"github.com/fil-forge/sprue/pkg/provisioning"
	"github.com/fil-forge/sprue/pkg/routing"
	"github.com/fil-forge/sprue/pkg/store/agent"
	"github.com/fil-forge/sprue/pkg/store/stripe"
	"github.com/fil-forge/ucantone/binding"
	"github.com/fil-forge/ucantone/did"
	"github.com/fil-forge/ucantone/errors"
	edm "github.com/fil-forge/ucantone/errors/datamodel"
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
)

// NewStripeAddHandler stores a chunk of data in a space as a stripe: it
// chooses a storage node for each slot by the placement rule, allocates each
// slot's piece on its node without a digest, and answers with the put and
// accept tasks of every slot. The stripe is pending until every piece is
// accepted.
func NewStripeAddHandler(id identity.Identity, provisioningSvc *provisioning.Service, router *routing.Service, nodeProvider piriclient.Provider, agentStore agent.Store, stripeStore stripe.Store, logger *zap.Logger) server.Route {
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
			site := make([]promise.AwaitOK, 0, len(slots))
			for i, slot := range slots {
				log := log.With(zap.Int("slot", i), zap.Stringer("provider", slot.provider.ID))
				putInv, _, err := genPut(pieces[i], cause, slot.inv, slot.ok, log)
				if err != nil {
					log.Error("failed to generate put invocation", zap.Error(err))
					rejectStripeSlots(ctx, nodeProvider, agentStore, slots, log)
					return fmt.Errorf("generating put invocation: %w", err)
				}
				accInv, err := stripeAcceptInvocation(ctx, nodeProvider, slot.provider, space, pieces[i], putInv)
				if err != nil {
					log.Error("failed to create accept invocation", zap.Error(err))
					rejectStripeSlots(ctx, nodeProvider, agentStore, slots, log)
					return fmt.Errorf("creating accept invocation: %w", err)
				}
				invs = append(invs, slot.inv, putInv, accInv)
				rcpts = append(rcpts, slot.rcpt)
				site = append(site, promise.AwaitOK{Task: accInv.Task().Link()})
				pending.Pieces = append(pending.Pieces, stripe.Piece{Provider: slot.provider.ID})
				expires = max(expires, slot.ok.Address.Expires)
			}

			// The stripe is given up on once no allocation can still take its
			// piece.
			pending.Deadline = time.Unix(expires, 0).Add(stripeAcceptGrace)
			if err := stripeStore.AddPending(ctx, pending); err != nil {
				log.Error("failed to store pending stripe", zap.Error(err))
				rejectStripeSlots(ctx, nodeProvider, agentStore, slots, log)
				return fmt.Errorf("storing pending stripe: %w", err)
			}

			res.SetMetadata(container.New(
				container.WithInvocations(invs...),
				container.WithReceipts(rcpts...),
			))
			return res.SetSuccess(&stripecmds.AddOK{Site: site})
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
	// unsupported records that a node refused the digest code. Once the
	// nodes run out, that refusal is the answer.
	unsupported := false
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
			if unsupported && errors.Is(err, routing.ErrCandidateUnavailable) {
				log.Warn("no storage node supports the digest code")
				return nil, blobcmds.ErrUnsupportedDigestCode
			}
			return nil, err
		}

		errs := make([]error, len(missing))
		var wg sync.WaitGroup
		for j, i := range missing {
			wg.Go(func() {
				slots[i], errs[j] = allocateStripeSlot(ctx, nodeProvider, agentStore, nodes[j], space, pieces[i], cause)
			})
		}
		wg.Wait()
		for j, i := range missing {
			if errs[j] == nil {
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
	piece blobcmds.BlobSpec,
	cause cid.Cid,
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
	}, proofStore)
	if err != nil {
		return nil, err
	}
	// A piece is always sent: the node cannot hold bytes it has no digest for.
	if ok.Address == nil {
		return nil, fmt.Errorf("allocation has no address to send the piece to")
	}
	if err := writeAgentMessage(ctx, agentStore, []ucan.Invocation{inv}, []ucan.Receipt{rcpt}); err != nil {
		return nil, fmt.Errorf("writing agent message: %w", err)
	}
	return &stripeSlot{provider: node, inv: inv, rcpt: rcpt, ok: *ok}, nil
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

// stripeAcceptInvocation returns the /blob/accept invocation for a slot's
// piece, to be executed once its /http/put is concluded.
func stripeAcceptInvocation(
	ctx context.Context,
	nodeProvider piriclient.Provider,
	node routing.StorageProviderInfo,
	space did.DID,
	piece blobcmds.BlobSpec,
	putInv ucan.Invocation,
) (ucan.Invocation, error) {
	client, err := nodeProvider.Client(node.ID, node.Endpoint)
	if err != nil {
		return nil, fmt.Errorf("creating piri client: %w", err)
	}
	// The proof chain for `/blob/accept` comes from the proofs the node
	// granted the upload service at registration.
	proofStore := ucanlib.NewContainerProofStore(node.Proofs)
	inv, _, err := client.AcceptInvocation(ctx, &piriclient.AcceptRequest{
		Space:         space,
		Blob:          piece,
		Put:           putInv.Task().Link(),
		PutInvocation: putInv,
	}, proofStore, invocation.WithNoNonce())
	return inv, err
}

// replayStripeAdd answers a /stripe/add with the result of an add that
// already ran: addRcpt's result, and for a success the allocate, put and
// accept tasks of every slot, with the receipts that exist.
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

	var invs []ucan.Invocation
	var rcpts []ucan.Receipt
	for slot, site := range addOK.Site {
		slotInvs, slotRcpts, err := addChain(ctx, agentStore, site.Task, log.With(zap.Int("slot", slot)))
		if err != nil {
			return err
		}
		invs = append(invs, slotInvs...)
		rcpts = append(rcpts, slotRcpts...)
	}
	res.SetMetadata(container.New(
		container.WithInvocations(invs...),
		container.WithReceipts(rcpts...),
	))
	return res.SetSuccess(&addOK)
}
