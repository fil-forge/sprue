//go:build !codegen

package stripetask

import (
	"bytes"
	"context"
	"fmt"
	"sync"

	blobcmds "github.com/fil-forge/libforge/commands/blob"
	stripecmds "github.com/fil-forge/libforge/commands/stripe"
	"github.com/fil-forge/libforge/erasure"
	ucanlib "github.com/fil-forge/libforge/ucan"
	"github.com/fil-forge/sprue/pkg/piriclient"
	"github.com/fil-forge/sprue/pkg/routing"
	"github.com/fil-forge/sprue/pkg/store/agent"
	"github.com/fil-forge/ucantone/did"
	"github.com/fil-forge/ucantone/errors"
	"github.com/fil-forge/ucantone/ipld/datamodel"
	"github.com/fil-forge/ucantone/ucan"
	"github.com/fil-forge/ucantone/ucan/container"
	"github.com/fil-forge/ucantone/ucan/invocation"
	"github.com/ipfs/go-cid"
	"github.com/multiformats/go-multihash"
	"go.uber.org/zap"
)

// maxCopies is the largest number of copies the copies scheme allows, so that
// no stripe has more slots than a Reed-Solomon stripe can.
const maxCopies = erasure.MaxSlots

// Pieces checks the arguments of a /stripe/add and returns the piece
// each slot's node is to allocate, in slot order, and the most pieces of the
// stripe a failure domain may hold. A failure of the arguments is a named
// error.
func Pieces(args *stripecmds.AddArguments) ([]blobcmds.BlobSpec, int, error) {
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

// slotMetadataKey is the key in the metadata of a /blob/allocate
// invocation that marks the allocation as a piece of a stripe. Its value is
// the piece's slot.
const slotMetadataKey = "stripe"

// SlotOf returns the slot an allocation was made for, and false for an
// allocation that is not a piece of a stripe.
func SlotOf(allocInv ucan.Invocation) (uint64, bool) {
	raw := allocInv.MetadataBytes()
	if len(raw) == 0 {
		return 0, false
	}
	var meta datamodel.Map
	if err := meta.UnmarshalCBOR(bytes.NewReader(raw)); err != nil {
		return 0, false
	}
	switch slot := meta[slotMetadataKey].(type) {
	case int64:
		if slot >= 0 {
			return uint64(slot), true
		}
	case uint64:
		return slot, true
	}
	return 0, false
}

// allocatedSlot is the allocation of one slot's piece on its storage node.
type allocatedSlot struct {
	provider routing.StorageProviderInfo
	inv      ucan.Invocation
	rcpt     ucan.Receipt
	ok       blobcmds.AllocateOK
}

// allocateSlots allocates each of a stripe's pieces on a storage node chosen
// by the placement rule, and returns the allocations in slot order.
//
// The slots are allocated together. A node that fails its allocation is left
// out, the slots that succeeded keep their nodes, and nodes are chosen for
// the failed slots alone, until every slot is allocated or the nodes left
// cannot hold the stripe. When it fails, the allocations that were made are
// rejected, so their nodes do not hold room for a stripe that will not come.
func allocateSlots(
	ctx context.Context,
	router *routing.Service,
	nodeProvider piriclient.Provider,
	agentStore agent.Store,
	space did.DID,
	pieces []blobcmds.BlobSpec,
	perDomain int,
	cause cid.Cid,
	log *zap.Logger,
) ([]allocatedSlot, error) {
	slots := make([]*allocatedSlot, len(pieces))
	var exclusions []did.DID
	// unsupported records that a node refused the digest code, allocated
	// that a node took a piece, and other that a node failed in some other
	// way. Once the nodes run out, the refusal is the answer only if every
	// node that answered gave it: a node that failed otherwise may support
	// the code.
	unsupported, allocated, other := false, false, false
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
			var made []allocatedSlot
			for _, slot := range slots {
				if slot != nil {
					made = append(made, *slot)
				}
			}
			rejectSlots(ctx, nodeProvider, agentStore, made, log)
			if unsupported && !allocated && !other && errors.Is(err, routing.ErrCandidateUnavailable) {
				log.Warn("no storage node supports the digest code")
				return nil, blobcmds.ErrUnsupportedDigestCode
			}
			return nil, err
		}

		errs := make([]error, len(missing))
		var wg sync.WaitGroup
		for j, i := range missing {
			wg.Go(func() {
				slots[i], errs[j] = allocateSlot(ctx, nodeProvider, agentStore, nodes[j], space, i, pieces[i], cause, log)
			})
		}
		wg.Wait()
		for j, i := range missing {
			// A node that made an allocation supports the digest code,
			// whether or not the allocation could be used.
			var unusable *unusableError
			if errs[j] == nil || errors.As(errs[j], &unusable) {
				allocated = true
			}
			if errs[j] == nil {
				continue
			}
			log.Warn("failed to allocate stripe piece",
				zap.Int("slot", i), zap.Stringer("candidate", nodes[j].ID), zap.Error(errs[j]))
			if hasName(errs[j], blobcmds.UnsupportedDigestCodeErrorName) {
				unsupported = true
			} else {
				other = true
			}
			slots[i] = nil
			exclusions = append(exclusions, nodes[j].ID)
		}
	}

	out := make([]allocatedSlot, len(slots))
	for i, slot := range slots {
		out[i] = *slot
	}
	return out, nil
}

// unusableError is the failure of an allocation that its storage node made
// and that cannot be used. The node has been asked to drop it.
type unusableError struct{ err error }

func (e *unusableError) Error() string { return e.err.Error() }
func (e *unusableError) Unwrap() error { return e.err }

// allocateSlot allocates one piece on a storage node and records the
// exchanged invocation and receipt in the agent store. An allocation the
// node made that cannot be used is rejected, and the error is an
// [unusableError].
func allocateSlot(
	ctx context.Context,
	nodeProvider piriclient.Provider,
	agentStore agent.Store,
	node routing.StorageProviderInfo,
	space did.DID,
	slot int,
	piece blobcmds.BlobSpec,
	cause cid.Cid,
	log *zap.Logger,
) (*allocatedSlot, error) {
	client, err := nodeProvider.Client(node.ID, node.Endpoint)
	if err != nil {
		return nil, fmt.Errorf("creating piri client: %w", err)
	}

	ctx, cancel := context.WithTimeout(ctx, nodeTimeout)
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
		invocation.WithMetadata(datamodel.Map{slotMetadataKey: int64(slot)}))
	if err != nil {
		return nil, err
	}
	made := allocatedSlot{provider: node, inv: inv, rcpt: rcpt, ok: *ok}
	// A piece is always sent: the node cannot hold bytes it has no digest for.
	if ok.Address == nil {
		rejectSlots(ctx, nodeProvider, agentStore, []allocatedSlot{made}, log)
		return nil, &unusableError{fmt.Errorf("allocation has no address to send the piece to")}
	}
	if err := writeMessage(ctx, agentStore, []ucan.Invocation{inv}, []ucan.Receipt{rcpt}); err != nil {
		// The node made the allocation, and nothing else will know of it.
		rejectSlots(ctx, nodeProvider, agentStore, []allocatedSlot{made}, log)
		return nil, &unusableError{fmt.Errorf("writing agent message: %w", err)}
	}
	return &made, nil
}

// rejectSlots asks each slot's storage node to drop its allocation, for
// a stripe that is not going to be stored. A node that cannot be reached is
// logged and skipped: its allocation expires on its own.
func rejectSlots(ctx context.Context, nodeProvider piriclient.Provider, agentStore agent.Store, slots []allocatedSlot, log *zap.Logger) {
	// The request may be ending because its context did.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), nodeTimeout)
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
			if err := writeMessage(ctx, agentStore, []ucan.Invocation{inv}, []ucan.Receipt{rcpt}); err != nil {
				log.Warn("failed to write agent message for rejected stripe allocation", zap.Error(err))
			}
		})
	}
	wg.Wait()
}

// writeMessage records invocations and receipts in the agent store.
func writeMessage(ctx context.Context, agentStore agent.Store, invs []ucan.Invocation, rcpts []ucan.Receipt) error {
	msg := container.New(container.WithInvocations(invs...), container.WithReceipts(rcpts...))
	return agentStore.Write(ctx, msg, agent.Index(msg))
}

// hasName reports whether err is, or wraps, a named failure called name, such
// as one decoded from a receipt.
func hasName(err error, name string) bool {
	var named errors.Named
	return errors.As(err, &named) && named.Name() == name
}
