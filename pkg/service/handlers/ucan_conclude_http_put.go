package handlers

import (
	"bytes"
	"context"
	"fmt"

	assertcmds "github.com/fil-forge/libforge/commands/assert"
	blobcmds "github.com/fil-forge/libforge/commands/blob"
	httpcmds "github.com/fil-forge/libforge/commands/http"
	ucancmds "github.com/fil-forge/libforge/commands/ucan"
	"github.com/fil-forge/libforge/digestutil"
	ucanlib "github.com/fil-forge/libforge/ucan"
	"github.com/fil-forge/sprue/pkg/piriclient"
	"github.com/fil-forge/sprue/pkg/routing"
	"github.com/fil-forge/sprue/pkg/store/agent"
	blobregistry "github.com/fil-forge/sprue/pkg/store/blob_registry"
	"github.com/fil-forge/sprue/pkg/stripetask"
	"github.com/fil-forge/ucantone/did"
	"github.com/fil-forge/ucantone/errors"
	edm "github.com/fil-forge/ucantone/errors/datamodel"
	"github.com/fil-forge/ucantone/ucan"
	"github.com/fil-forge/ucantone/ucan/container"
	"github.com/fil-forge/ucantone/ucan/invocation"
	"github.com/fil-forge/ucantone/ucan/receipt"
	"github.com/fil-forge/ucantone/validator"
	"github.com/ipfs/go-cid"
	"github.com/multiformats/go-multihash"
	"go.uber.org/zap"
)

// containerTokenBudget leaves headroom under container.MaxTokens for the tokens
// the server wraps around ours — the conclusion's own receipt, and whatever a
// sibling conclusion handler contributes to the same response. A package-level
// var so tests can shrink it: reaching the real budget takes a couple of
// thousand blobs, which is far too slow to drive through a unit test.
var containerTokenBudget = container.MaxTokens - 256

// concludedPut is one delivered /http/put receipt resolved to the allocation
// it fulfils — the space, blob and provider its acceptance needs. The blob
// always carries its digest: for an allocation that named only the hash
// function, it is the digest the put receipt reports.
type concludedPut struct {
	putInv    ucan.Invocation
	provider  did.DID
	space     did.DID
	blob      blobcmds.Blob
	cause     cid.Cid
	acceptReq *piriclient.AcceptRequest
}

func NewHTTPPutConcludeHandler(
	router *routing.Service,
	nodeProvider piriclient.Provider,
	agentStore agent.Store,
	blobRegistry blobregistry.Store,
	stripePuts stripetask.PutRecorder,
	logger *zap.Logger,
) ConclusionHandler {
	log := logger.With(
		zap.Stringer("handler", ucancmds.Conclude),
		zap.Stringer("conclude", httpcmds.Put),
	)
	return ConclusionHandler{
		Command: httpcmds.Put.Command,
		Handler: func(ctx context.Context, conclusions []Conclusion) (ucan.Container, error) {
			if len(conclusions) == 0 {
				return nil, nil
			}
			log := log.With(zap.Int("puts", len(conclusions)))
			log.Debug("handling conclude")

			allocInvs, err := allocationsOf(ctx, agentStore, conclusions, log)
			if err != nil {
				return nil, err
			}

			// A put that filled a slot of a stripe is recorded against the
			// stripe, whatever its outcome. Its piece is not a blob of the
			// space: it is not accepted here and not listed in the space.
			// The puts that complete a stripe are answered with its
			// /stripe/accept receipt.
			conclusions, stripes, err := recordStripePuts(ctx, agentStore, stripePuts, allocInvs, conclusions, log)
			if err != nil {
				return nil, err
			}
			var invocations []ucan.Invocation
			var receipts []ucan.Receipt
			for _, outcome := range stripes {
				invocations = append(invocations, outcome.Invocations()...)
				receipts = append(receipts, outcome.Receipts()...)
			}

			// A failed /http/put means the bytes never landed, so there is
			// nothing to accept. The delivery itself is still valid — the
			// client is reporting a real outcome — so the failure is skipped
			// rather than failing the whole conclusion.
			delivered := make([]Conclusion, 0, len(conclusions))
			for _, c := range conclusions {
				if c.Receipt.Out().IsErr() {
					log.Warn("skipping conclusion of a failed put",
						zap.Stringer("ran", c.Receipt.Ran()))
					continue
				}
				delivered = append(delivered, c)
			}
			if len(delivered) == 0 {
				if len(receipts) == 0 {
					return nil, nil
				}
				return concludeResponse(invocations, receipts, log), nil
			}

			puts, err := resolveAllocations(allocInvs, delivered, log)
			if err != nil {
				return nil, err
			}

			// One request per provider rather than per blob: the accepts of a
			// batch usually land on very few nodes.
			var providers []did.DID
			byProvider := map[did.DID][]*concludedPut{}
			for _, put := range puts {
				if _, seen := byProvider[put.provider]; !seen {
					providers = append(providers, put.provider)
				}
				byProvider[put.provider] = append(byProvider[put.provider], put)
			}

			for _, provider := range providers {
				invs, rcpts, err := acceptOnProvider(
					ctx, router, nodeProvider, agentStore, blobRegistry,
					provider, byProvider[provider], log)
				invocations = append(invocations, invs...)
				receipts = append(receipts, rcpts...)
				if err != nil {
					return concludeResponse(invocations, receipts, log), err
				}
			}
			return concludeResponse(invocations, receipts, log), nil
		},
	}
}

// putDestination returns the task link of the allocation a /http/put sends
// its bytes to.
func putDestination(put ucan.Invocation) (cid.Cid, error) {
	var putArgs httpcmds.PutArguments
	if err := putArgs.UnmarshalCBOR(bytes.NewReader(put.ArgumentsBytes())); err != nil {
		return cid.Undef, fmt.Errorf("unmarshaling HTTP PUT arguments: %w", err)
	}
	return putArgs.Destination.Task, nil
}

// allocationsOf fetches the allocate invocation each concluded put names, by
// task link. They are fetched from the agent store in one lookup, so a batch
// costs one round trip rather than one per blob. An allocation the store does
// not hold is absent from the result.
func allocationsOf(ctx context.Context, agentStore agent.Store, conclusions []Conclusion, log *zap.Logger) (map[cid.Cid]ucan.Invocation, error) {
	allocTasks := make([]cid.Cid, len(conclusions))
	for i, conclusion := range conclusions {
		task, err := putDestination(conclusion.Invocation)
		if err != nil {
			log.Error("failed to unmarshal HTTP PUT arguments",
				zap.Stringer("ran", conclusion.Receipt.Ran()), zap.Error(err))
			return nil, err
		}
		allocTasks[i] = task
	}
	allocInvs, err := agentStore.GetInvocations(ctx, allocTasks)
	if err != nil {
		log.Error("failed to get allocation invocations", zap.Error(err))
		return nil, fmt.Errorf("getting allocation invocations: %w", err)
	}
	return allocInvs, nil
}

// recordStripePuts records the conclusions whose allocations are pieces of a
// stripe, one task for each stripe. It returns the conclusions that are left,
// which are the puts of blobs, and the outcome of each stripe these puts
// completed.
//
// A put that failed, or that reports no digest of the allocation's hash
// function, is recorded as failed, so the stripe can be given up on.
//
// The first report for a slot stands, so a report is recorded only for the
// put this service issued for the slot, with a receipt signed by that put's
// issuer. Any other report is dropped and leaves the slot open.
func recordStripePuts(ctx context.Context, agentStore agent.Store, recorder stripetask.PutRecorder, allocInvs map[cid.Cid]ucan.Invocation, conclusions []Conclusion, log *zap.Logger) ([]Conclusion, []ucan.Container, error) {
	type slotPut struct {
		conclusion Conclusion
		allocInv   ucan.Invocation
		slot       uint64
	}
	var slotPuts []slotPut
	var putTasks []cid.Cid
	blobs := make([]Conclusion, 0, len(conclusions))
	for _, conclusion := range conclusions {
		// The destination was decoded once already, by allocationsOf.
		allocTask, _ := putDestination(conclusion.Invocation)
		allocInv, ok := allocInvs[allocTask]
		if !ok {
			blobs = append(blobs, conclusion)
			continue
		}
		slot, ok := stripetask.SlotOf(allocInv)
		if !ok {
			blobs = append(blobs, conclusion)
			continue
		}
		slotPuts = append(slotPuts, slotPut{conclusion, allocInv, slot})
		putTasks = append(putTasks, conclusion.Invocation.Task().Link())
	}
	if len(slotPuts) == 0 {
		return blobs, nil, nil
	}
	issuedPuts, err := agentStore.GetInvocations(ctx, putTasks)
	if err != nil {
		log.Error("failed to get put invocations", zap.Error(err))
		return nil, nil, fmt.Errorf("getting put invocations: %w", err)
	}

	var adds []cid.Cid
	byAdd := map[cid.Cid][]stripetask.Put{}
	for i, sp := range slotPuts {
		conclusion, allocInv, slot := sp.conclusion, sp.allocInv, sp.slot
		log := log.With(zap.Stringer("ran", conclusion.Receipt.Ran()), zap.Uint64("slot", slot))

		issued, ok := issuedPuts[putTasks[i]]
		if !ok {
			log.Warn("dropping the report of a put that was not issued for the stripe")
			continue
		}
		if err := verifyPutReceipt(ctx, issued, conclusion.Receipt); err != nil {
			log.Warn("dropping an unverified report of a stripe put", zap.Error(err))
			continue
		}

		var allocArgs blobcmds.AllocateArguments
		if err := allocArgs.UnmarshalCBOR(bytes.NewReader(allocInv.ArgumentsBytes())); err != nil {
			log.Error("failed to unmarshal allocate arguments", zap.Error(err))
			return nil, nil, fmt.Errorf("unmarshaling allocate arguments: %w", err)
		}
		put := stripetask.Put{Slot: slot}
		if conclusion.Receipt.Out().IsErr() {
			log.Warn("put of a stripe piece failed")
		} else if digest, err := putDigest(conclusion.Receipt, allocArgs.Blob.DigestCode()); err != nil {
			log.Warn("put of a stripe piece reports no usable digest", zap.Error(err))
		} else if encoded, err := receipt.Encode(conclusion.Receipt); err != nil {
			log.Error("failed to encode put receipt", zap.Error(err))
			return nil, nil, fmt.Errorf("encoding put receipt: %w", err)
		} else {
			put.Digest, put.Receipt = digest, encoded
		}
		if _, seen := byAdd[allocArgs.Cause]; !seen {
			adds = append(adds, allocArgs.Cause)
		}
		byAdd[allocArgs.Cause] = append(byAdd[allocArgs.Cause], put)
	}

	var outcomes []ucan.Container
	for _, add := range adds {
		outcome, err := recorder.RecordPuts(ctx, add, byAdd[add])
		if err != nil {
			log.Error("failed to record stripe puts", zap.Stringer("cause", add), zap.Error(err))
			return nil, nil, fmt.Errorf("recording stripe puts: %w", err)
		}
		if outcome != nil {
			outcomes = append(outcomes, outcome)
		}
	}
	return blobs, outcomes, nil
}

// verifyPutReceipt checks that rcpt is signed by the issuer of put.
func verifyPutReceipt(ctx context.Context, put ucan.Invocation, rcpt ucan.Receipt) error {
	if rcpt.Issuer() != put.Issuer() {
		return fmt.Errorf("receipt is issued by %s, the put by %s", rcpt.Issuer(), put.Issuer())
	}
	// A receipt is an /ucan/assert/receipt invocation on the wire; verify its
	// signature as one.
	rcptInv, err := invocation.Decode(rcpt.Bytes())
	if err != nil {
		return fmt.Errorf("decoding receipt: %w", err)
	}
	if err := validator.ValidateToken(ctx, rcptInv); err != nil {
		return fmt.Errorf("verifying receipt: %w", err)
	}
	return nil
}

// resolveAllocations turns each delivered put receipt into the allocation it
// fulfils, from the allocate invocations that allocationsOf fetched. The
// allocate invocation names the provider (its subject) and carries the space,
// blob and cause; without it there is no acceptance to make, so a failure
// here fails the conclusion.
//
// An allocation that named only the hash function takes its digest from the
// put receipt, which is the only place it is reported. A receipt that reports
// none has nothing to accept, and is skipped like a failed put.
func resolveAllocations(allocInvs map[cid.Cid]ucan.Invocation, conclusions []Conclusion, log *zap.Logger) ([]*concludedPut, error) {
	allocTasks := make([]cid.Cid, len(conclusions))
	for i, conclusion := range conclusions {
		task, err := putDestination(conclusion.Invocation)
		if err != nil {
			return nil, err
		}
		allocTasks[i] = task
	}

	puts := make([]*concludedPut, 0, len(conclusions))
	for i, conclusion := range conclusions {
		log := log.With(
			zap.Stringer("ran", conclusion.Receipt.Ran()),
			zap.Stringer("allocation", allocTasks[i]),
		)
		allocInv, ok := allocInvs[allocTasks[i]]
		if !ok {
			log.Error("failed to get allocation invocation", zap.Error(agent.ErrInvocationNotFound))
			return nil, fmt.Errorf("getting allocation invocation: %w", agent.ErrInvocationNotFound)
		}

		var allocArgs blobcmds.AllocateArguments
		if err := allocArgs.UnmarshalCBOR(bytes.NewReader(allocInv.ArgumentsBytes())); err != nil {
			log.Error("failed to unmarshal allocate arguments", zap.Error(err))
			return nil, fmt.Errorf("unmarshaling allocate arguments: %w", err)
		}

		// The accept names the blob as the allocation did, so its task link
		// is the one /blob/add returned as AddOK.Site.
		acceptReq := &piriclient.AcceptRequest{
			Space:         allocArgs.Space,
			Blob:          allocArgs.Blob,
			Put:           conclusion.Invocation.Task().Link(),
			PutInvocation: conclusion.Invocation,
			PutReceipt:    conclusion.Receipt,
		}
		digest, ok := allocArgs.Blob.Digest()
		if !ok {
			var err error
			digest, err = putDigest(conclusion.Receipt, allocArgs.Blob.DigestCode())
			if err != nil {
				log.Warn("skipping conclusion of a put that reports no usable digest", zap.Error(err))
				continue
			}
		}

		puts = append(puts, &concludedPut{
			putInv: conclusion.Invocation,
			// The allocate invocation's subject and audience are both the
			// storage provider (its proofs are rooted at the provider).
			// The space travels in the allocate arguments rather than on
			// the subject.
			provider:  allocInv.Subject(),
			space:     allocArgs.Space,
			blob:      blobcmds.Blob{Digest: digest, Size: allocArgs.Blob.Size()},
			cause:     allocArgs.Cause,
			acceptReq: acceptReq,
		})
	}
	return puts, nil
}

// putDigest returns the digest a put receipt reports for a blob allocated with
// only its hash function, checking it is a digest of that function.
func putDigest(rcpt ucan.Receipt, code uint64) (multihash.Multihash, error) {
	out, _ := rcpt.Out().Unpack()
	var putOK httpcmds.PutOK
	if err := putOK.UnmarshalCBOR(bytes.NewReader(out)); err != nil {
		return nil, fmt.Errorf("decoding put result: %w", err)
	}
	if putOK.Blob == nil {
		return nil, fmt.Errorf("put result reports no digest")
	}
	decoded, err := multihash.Decode(putOK.Blob.Digest)
	if err != nil {
		return nil, fmt.Errorf("decoding reported digest: %w", err)
	}
	if decoded.Code != code {
		return nil, fmt.Errorf("reported digest has code 0x%x, allocation names 0x%x", decoded.Code, code)
	}
	return putOK.Blob.Digest, nil
}

// concludeResponse packs the acceptances into the conclusion's response.
// Returning them is a courtesy that saves the deliverer a poll per blob, not
// part of the result, so a conclusion too large to answer in one container
// answers with none: the artifacts are all persisted either way, and the
// deliverer falls back to the receipts endpoint. Trimming is all-or-nothing
// on purpose — handing back an accept receipt without the location commitment
// it names would look like a malformed acceptance rather than a missing one.
func concludeResponse(invs []ucan.Invocation, rcpts []ucan.Receipt, log *zap.Logger) ucan.Container {
	ct := container.New(
		container.WithInvocations(invs...),
		container.WithReceipts(rcpts...),
	)
	// Measure the container rather than the slices handed in. It deduplicates
	// by link, and an accept receipt arrives twice — once as the result of its
	// own invocation and again in the node's response metadata — so the raw
	// lengths overstate what actually gets encoded.
	tokens := len(ct.Invocations()) + len(ct.Receipts()) + len(ct.Delegations())
	if tokens > containerTokenBudget {
		log.Warn("conclusion too large to answer in one container; the deliverer must poll for its receipts",
			zap.Int("tokens", tokens), zap.Int("budget", containerTokenBudget))
		return nil
	}
	return ct
}

// acceptance is one accepted blob together with the artifacts the node
// attached to it: the location commitment its receipt names and the PDP
// promise it awaits.
type acceptance struct {
	invs  []ucan.Invocation
	rcpts []ucan.Receipt
}

func (a acceptance) tokens() int { return len(a.invs) + len(a.rcpts) }

// groupAcceptances pairs each accept receipt with the artifacts the node
// attached to it. The node attaches them per request rather than per blob, so
// an acceptance claims its own by the links its receipt names. Whatever no
// acceptance claims is kept as a group of its own so it is still persisted.
func groupAcceptances(results []piriclient.AcceptResult, metas []ucan.Container) []acceptance {
	invsByLink := make(map[cid.Cid]ucan.Invocation)
	invsByTask := make(map[cid.Cid]ucan.Invocation)
	rcptsByRan := make(map[cid.Cid][]ucan.Receipt)
	for _, meta := range metas {
		if meta == nil {
			continue
		}
		for _, inv := range meta.Invocations() {
			invsByLink[inv.Link()] = inv
			invsByTask[inv.Task().Link()] = inv
		}
		for _, rcpt := range meta.Receipts() {
			rcptsByRan[rcpt.Ran()] = append(rcptsByRan[rcpt.Ran()], rcpt)
		}
	}

	claimedInvs := make(map[cid.Cid]bool)
	claimedRcpts := make(map[cid.Cid]bool)
	var acceptances []acceptance
	for _, res := range results {
		// A chunk that never ran has no receipt; persisting its invocation
		// alone would index an accept task that was never executed.
		if res.Receipt == nil {
			continue
		}
		a := acceptance{
			invs:  []ucan.Invocation{res.Invocation},
			rcpts: []ucan.Receipt{res.Receipt},
		}
		claimedRcpts[res.Receipt.Link()] = true
		for _, link := range attachedLinks(res.Receipt) {
			// A node names its location commitment by the invocation's own
			// link and its PDP promise by a task, so both indexes are tried.
			inv, ok := invsByLink[link]
			if !ok {
				inv, ok = invsByTask[link]
			}
			if !ok || claimedInvs[inv.Link()] {
				continue
			}
			claimedInvs[inv.Link()] = true
			a.invs = append(a.invs, inv)
			for _, rcpt := range rcptsByRan[inv.Task().Link()] {
				if claimedRcpts[rcpt.Link()] {
					continue
				}
				claimedRcpts[rcpt.Link()] = true
				a.rcpts = append(a.rcpts, rcpt)
			}
		}
		acceptances = append(acceptances, a)
	}

	// In the order the node sent them, so what lands in which message does
	// not depend on map iteration order.
	for _, meta := range metas {
		if meta == nil {
			continue
		}
		for _, inv := range meta.Invocations() {
			if !claimedInvs[inv.Link()] {
				claimedInvs[inv.Link()] = true
				acceptances = append(acceptances, acceptance{invs: []ucan.Invocation{inv}})
			}
		}
		for _, rcpt := range meta.Receipts() {
			if !claimedRcpts[rcpt.Link()] {
				claimedRcpts[rcpt.Link()] = true
				acceptances = append(acceptances, acceptance{rcpts: []ucan.Receipt{rcpt}})
			}
		}
	}
	return acceptances
}

// acceptResult decodes what a successful accept receipt reports and checks it
// is an acceptance anyone can use: one that names the location commitment the
// deliverer needs and the PDP task it promises. A node answering success with
// anything less has not accepted the blob, whatever its receipt says.
func acceptResult(rcpt ucan.Receipt) (*blobcmds.AcceptOK, error) {
	out, _ := rcpt.Out().Unpack()
	var acceptOK blobcmds.AcceptOK
	if err := acceptOK.UnmarshalCBOR(bytes.NewReader(out)); err != nil {
		return nil, fmt.Errorf("decoding accept result: %w", err)
	}
	if !acceptOK.Site.Defined() {
		return nil, fmt.Errorf("accept result names no location commitment")
	}
	if !acceptOK.PDP.Task.Defined() {
		return nil, fmt.Errorf("accept result names no PDP task")
	}
	return &acceptOK, nil
}

// attachedLinks reports what an accept receipt names: its location commitment
// and the PDP task it promises. A failure receipt, or a success whose result
// is unusable, names nothing.
func attachedLinks(rcpt ucan.Receipt) []cid.Cid {
	if rcpt.Out().IsErr() {
		return nil
	}
	acceptOK, err := acceptResult(rcpt)
	if err != nil {
		return nil
	}
	return []cid.Cid{acceptOK.Site, acceptOK.PDP.Task}
}

// writeAgentMessages persists acceptances as one or more agent messages, each
// within a container's token budget. A single message per call would fail to
// encode once a conclusion is large enough, losing the record of acceptances
// the node has already performed.
//
// An acceptance is never split across messages. The receipts endpoint answers
// a poll from the messages the store indexes under the polled task, and a
// location commitment is indexed under its own task, not the acceptance's, so
// a commitment in another message is unreachable from the accept task the
// deliverer polls — leaving it an acceptance it cannot use.
func writeAgentMessages(ctx context.Context, agentStore agent.Store, acceptances []acceptance) error {
	var invs []ucan.Invocation
	var rcpts []ucan.Receipt
	flush := func() error {
		err := writeAgentMessage(ctx, agentStore, invs, rcpts)
		invs, rcpts = nil, nil
		return err
	}
	for _, a := range acceptances {
		if len(invs)+len(rcpts) > 0 && len(invs)+len(rcpts)+a.tokens() > containerTokenBudget {
			if err := flush(); err != nil {
				return err
			}
		}
		invs = append(invs, a.invs...)
		rcpts = append(rcpts, a.rcpts...)
	}
	if len(invs)+len(rcpts) > 0 {
		return flush()
	}
	return nil
}

// acceptOnProvider accepts every concluded put that landed on one provider,
// persists the results, and registers the blobs that were accepted. It
// returns the accept invocations and receipts (with the extras the node
// attached — the location commitments and PDP promises) for the conclude
// response, so a deliverer reads each blob's outcome from the answer rather
// than polling for it.
//
// A blob whose acceptance failed is reported by its own failure receipt and
// is not registered, as is one whose success result does not decode as an
// acceptance; neither is an error for the rest of the batch. An error means
// the provider could not be reached at all.
func acceptOnProvider(
	ctx context.Context,
	router *routing.Service,
	nodeProvider piriclient.Provider,
	agentStore agent.Store,
	blobRegistry blobregistry.Store,
	provider did.DID,
	puts []*concludedPut,
	log *zap.Logger,
) ([]ucan.Invocation, []ucan.Receipt, error) {
	log = log.With(zap.Stringer("provider", provider), zap.Int("blobs", len(puts)))

	info, err := router.GetProviderInfo(ctx, provider)
	if err != nil {
		log.Error("failed to get storage provider info", zap.Error(err))
		return nil, nil, fmt.Errorf("getting storage provider info: %w", err)
	}
	client, err := nodeProvider.Client(info.ID, info.Endpoint)
	if err != nil {
		log.Error("failed to create piri node", zap.Error(err))
		return nil, nil, fmt.Errorf("creating client: %w", err)
	}
	proofStore := ucanlib.NewContainerProofStore(info.Proofs)

	reqs := make([]*piriclient.AcceptRequest, len(puts))
	for i, put := range puts {
		reqs[i] = put.acceptReq
	}
	// Must match the accInv constructed in blob_add.go maybeAccept:
	// (1) Put = putInv.Task().Link() and
	// (2) WithNoNonce, so this invocation's CID matches the one whose
	// task link was returned to the client as AddOK.Site.Task and is
	// what the client polls the receipts endpoint for. A divergence
	// here means the receipt is stored under a CID nobody polls for,
	// producing "receipt not found after N attempts" client-side.
	// AcceptBatch may fail partway and still return the chunks it completed.
	// Those acceptances exist on the node, so they are persisted and
	// registered below before the error is reported; dropping them would
	// leave the node holding blobs sprue has no record of.
	results, metas, acceptErr := client.AcceptBatch(ctx, reqs, proofStore, invocation.WithNoNonce())
	if acceptErr != nil {
		log.Error("failed to execute blob accept", zap.Error(acceptErr))
		acceptErr = fmt.Errorf("executing blob accept: %w", acceptErr)
	}

	// The accept receipts and the artifacts piri attached to them (location
	// commitments, PDP promises) are persisted together, which is what makes
	// them retrievable by task link from the receipts endpoint.
	//
	// Written in container-sized messages: one container cannot hold more
	// than containerTokenBudget tokens, and a large conclusion produces more
	// than that. Persistence has to succeed whatever the batch size, since it
	// is what makes these receipts retrievable by task link afterwards.
	acceptances := groupAcceptances(results, metas)
	var accInvs []ucan.Invocation
	var accRcpts []ucan.Receipt
	for _, a := range acceptances {
		accInvs = append(accInvs, a.invs...)
		accRcpts = append(accRcpts, a.rcpts...)
	}
	if err := writeAgentMessages(ctx, agentStore, acceptances); err != nil {
		log.Error("failed to write agent message", zap.Error(err))
		return accInvs, accRcpts, fmt.Errorf("writing agent message: %w", err)
	}

	claims := invocationsByLink(metas)
	for i, res := range results {
		put := puts[i]
		log := log.With(
			zap.Stringer("space", put.space),
			zap.String("digest", digestutil.Format(put.blob.Digest)),
		)
		if res.Receipt == nil {
			// The request carrying this accept never completed — it failed, or
			// an earlier chunk did and this one was never issued. Nothing
			// attests the blob was accepted, so it is not registered; the
			// deliverer sees a missing receipt and can retry.
			log.Error("blob accept was not executed")
			continue
		}
		log = log.With(zap.Stringer("accept", res.Invocation.Task().Link()))
		if res.Receipt.Out().IsErr() {
			_, x := res.Receipt.Out().Unpack()
			var model edm.ErrorModel
			if err := model.UnmarshalCBOR(bytes.NewReader(x)); err != nil {
				log.Error("failed to unmarshal blob accept execution failure", zap.Error(err), zap.Binary("input", x))
				continue
			}
			log.Error("failed execution of blob accept", zap.String("name", model.ErrorName), zap.Error(model))
			continue
		}
		// A success receipt whose result is not a usable acceptance registers
		// nothing: the node has not shown where the blob is. The receipt still
		// goes back to the deliverer, who fails to unpack it the same way.
		acceptOK, err := acceptResult(res.Receipt)
		if err != nil {
			log.Error("malformed blob accept result", zap.Error(err))
			continue
		}
		log.Debug("accept success", zap.Stringer("site", acceptOK.Site))
		// The node computed the digest of a blob allocated without one, and
		// its location commitment names it. Registering under a digest the
		// commitment does not name would index content the node never
		// claimed to hold.
		if _, hashed := put.acceptReq.Blob.Digest(); !hashed {
			if err := checkLocationContent(claims[acceptOK.Site], put.blob.Digest); err != nil {
				log.Error("location commitment does not match the put", zap.Error(err))
				continue
			}
		}
		err = blobRegistry.Register(ctx, put.space, put.blob, put.cause)
		// it's ok if there's already a registration of this blob in this space
		if err != nil && !errors.Is(err, blobregistry.ErrEntryExists) {
			return accInvs, accRcpts, err
		}
	}
	return accInvs, accRcpts, acceptErr
}

// invocationsByLink indexes the invocations a node attached to its responses.
func invocationsByLink(metas []ucan.Container) map[cid.Cid]ucan.Invocation {
	invs := make(map[cid.Cid]ucan.Invocation)
	for _, meta := range metas {
		if meta == nil {
			continue
		}
		for _, inv := range meta.Invocations() {
			invs[inv.Link()] = inv
		}
	}
	return invs
}

// checkLocationContent checks that claim is a location commitment for digest.
func checkLocationContent(claim ucan.Invocation, digest multihash.Multihash) error {
	if claim == nil {
		return fmt.Errorf("location commitment not in the response")
	}
	if claim.Command() != assertcmds.Location.Command {
		return fmt.Errorf("site is a %s invocation", claim.Command())
	}
	var args assertcmds.LocationArguments
	if err := args.UnmarshalCBOR(bytes.NewReader(claim.ArgumentsBytes())); err != nil {
		return fmt.Errorf("decoding location commitment: %w", err)
	}
	if !bytes.Equal(args.Content, digest) {
		return fmt.Errorf("location commitment names %s, put reports %s",
			digestutil.Format(args.Content), digestutil.Format(digest))
	}
	return nil
}
