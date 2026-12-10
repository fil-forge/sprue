package handlers

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
	"time"

	blobcmds "github.com/fil-forge/libforge/commands/blob"
	httpcmds "github.com/fil-forge/libforge/commands/http"
	stripecmds "github.com/fil-forge/libforge/commands/stripe"
	"github.com/fil-forge/libforge/taskrunner"
	"github.com/fil-forge/sprue/internal/testutil"
	"github.com/fil-forge/sprue/pkg/httpput"
	"github.com/fil-forge/sprue/pkg/store/agent"
	"github.com/fil-forge/sprue/pkg/store/replica"
	"github.com/fil-forge/sprue/pkg/store/stripe"
	"github.com/fil-forge/sprue/pkg/stripetask"
	"github.com/fil-forge/sprue/pkg/taskqueue"
	"github.com/fil-forge/ucantone/did"
	edm "github.com/fil-forge/ucantone/errors/datamodel"
	"github.com/fil-forge/ucantone/execution"
	"github.com/fil-forge/ucantone/ipld/datamodel"
	"github.com/fil-forge/ucantone/server"
	"github.com/fil-forge/ucantone/ucan"
	"github.com/fil-forge/ucantone/ucan/container"
	"github.com/fil-forge/ucantone/ucan/delegation"
	"github.com/fil-forge/ucantone/ucan/invocation"
	"github.com/fil-forge/ucantone/ucan/promise"
	"github.com/fil-forge/ucantone/ucan/receipt"
	"github.com/ipfs/go-cid"
	"github.com/multiformats/go-multihash"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
)

// stripePutWorld is a stripeWorld on Postgres, with the task queues running
// and the handler that concludes puts.
type stripePutWorld struct {
	*stripeWorld
	conclude ConclusionHandler
	remove   server.Route
	// blobRemove is /blob/remove over the same stores.
	blobRemove server.Route
}

// newStripePutWorld starts one node in each of the given number of enclosures.
func newStripePutWorld(t *testing.T, enclosures int) *stripePutWorld {
	t.Helper()
	logger := zaptest.NewLogger(t)
	w := &stripePutWorld{stripeWorld: newStripeWorld(t, enclosures, 1)}
	w.conclude = NewHTTPPutConcludeHandler(w.router, w.nodeProvider, flakyAgentStore{w.agentStore, w.stripeWorld}, w.blobReg, w.stripes, w.tasks, logger)
	w.remove = NewStripeRemoveHandler(w.tasks, logger)
	w.blobRemove = NewBlobRemoveHandler(w.router, w.nodeProvider, w.agentStore, w.blobReg, w.replicas, w.stripes, logger)
	return w
}

// expire runs the stripe's deadline now, and waits for it.
func (w *stripePutWorld) expire(t *testing.T, add stripeAddResult) {
	t.Helper()
	subject := taskqueue.StripeSubject(add.inv.Task().Link())
	due, err := w.runner.Expedite(t.Context(), taskqueue.Stripe, subject, stripetask.ActionAccept)
	require.NoError(t, err)
	require.Len(t, due[subject], 1, "the stripe has one deadline")
	_, err = w.runner.Wait(t.Context(), taskqueue.Stripe, due[subject][0])
	require.NoError(t, err)
}

// removeStripe invokes /stripe/remove on a space with a delegation from the
// space, and returns the invocation and its receipt.
func (w *stripePutWorld) removeStripe(t *testing.T, space ucan.Issuer, link cid.Cid) (ucan.Invocation, ucan.Receipt) {
	t.Helper()
	proof := testutil.Must(delegation.Delegate(space, testutil.Alice.DID(), space.DID(), stripecmds.Remove.Command, delegation.WithNoExpiration()))(t)
	inv := testutil.Must(stripecmds.Remove.Invoke(testutil.Alice, space.DID(), &stripecmds.RemoveArguments{Stripe: link},
		invocation.WithAudience(w.uploadService.DID()), invocation.WithProofs(proof.Link())))(t)
	req := execution.NewRequest(t.Context(), inv, execution.WithDelegations(proof))
	res := testutil.Must(execution.NewResponse(inv.Task().Link(), execution.WithIssuer(w.uploadService)))(t)
	require.NoError(t, w.remove.Handler([]execution.Batch{{Request: req, Response: res}}))
	return inv, res.Receipt()
}

// releases returns the /blob/release invocations the nodes received, by
// node.
func (w *stripePutWorld) releases() map[did.DID][]digestlessRelease {
	out := map[did.DID][]digestlessRelease{}
	for id, node := range w.nodes {
		if rels := node.Releases(); len(rels) > 0 {
			out[id] = rels
		}
	}
	return out
}

// registerBlob lists a blob with digest in the space as one that node
// accepted, with the receipt chain that says so.
func (w *stripePutWorld) registerBlob(t *testing.T, node did.DID, digest multihash.Multihash) {
	t.Helper()
	blob := blobcmds.Blob{Digest: digest, Size: 1024}
	accInv := testutil.Must(blobcmds.Accept.Invoke(w.uploadService, node, &blobcmds.AcceptArguments{
		Space: w.space.DID(),
		Blob:  blobcmds.SpecFromBlob(blob),
		Put:   promise.AwaitOK{Task: testutil.RandomCID(t)},
	}, invocation.WithAudience(node)))(t)
	add := testutil.RandomCID(t)
	addRcpt := testutil.Must(receipt.IssueOK(w.uploadService, add, &blobcmds.AddOK{Site: promise.AwaitOK{Task: accInv.Task().Link()}}))(t)
	msg := container.New(container.WithInvocations(accInv), container.WithReceipts(addRcpt))
	require.NoError(t, w.agentStore.Write(t.Context(), msg, agent.Index(msg)))
	require.NoError(t, w.blobReg.Register(t.Context(), w.space.DID(), blob, add))
}

// removeBlob invokes /blob/remove on the space.
func (w *stripePutWorld) removeBlob(t *testing.T, digest multihash.Multihash) ucan.Receipt {
	t.Helper()
	inv := testutil.Must(blobcmds.Remove.Invoke(w.space, w.space.DID(), &blobcmds.RemoveArguments{Digest: digest},
		invocation.WithAudience(w.uploadService.DID())))(t)
	req := execution.NewRequest(t.Context(), inv)
	res := testutil.Must(execution.NewResponse(inv.Task().Link(), execution.WithIssuer(w.uploadService)))(t)
	require.NoError(t, w.blobRemove.Handler([]execution.Batch{{Request: req, Response: res}}))
	return res.Receipt()
}

// releasesDone waits for every release queued for digest to have run.
func (w *stripePutWorld) releasesDone(t *testing.T, digest multihash.Multihash) {
	t.Helper()
	var subjects []string
	for node := range w.nodes {
		subjects = append(subjects, taskqueue.SpaceNodePieceSubject(w.space.DID(), node, digest))
	}
	pending, err := w.runner.Pending(t.Context(), taskqueue.SpaceNodePiece, subjects)
	require.NoError(t, err)
	for _, ids := range pending {
		_, err := w.runner.WaitAll(t.Context(), taskqueue.SpaceNodePiece, ids...)
		require.NoError(t, err)
	}
}

// awaitReleases waits for the nodes to have received n releases in all, and
// returns them by node.
func (w *stripePutWorld) awaitReleases(t *testing.T, n int) map[did.DID][]digestlessRelease {
	t.Helper()
	count := func() int {
		total := 0
		for _, rels := range w.releases() {
			total += len(rels)
		}
		return total
	}
	require.Eventually(t, func() bool { return count() >= n }, 10*time.Second, 20*time.Millisecond, "releases received")
	require.Equal(t, n, count())
	return w.releases()
}

// put is the conclusion of slot's /http/put, reporting digest. A nil digest
// is a put that failed.
func (w *stripePutWorld) put(t *testing.T, add stripeAddResult, slot int, digest multihash.Multihash) Conclusion {
	t.Helper()
	signer := testutil.Must(httpput.Key(add.inv.Task().Link().Hash()))(t)
	task := add.slots[slot].putInv.Task().Link()
	var rcpt ucan.Receipt
	if digest == nil {
		rcpt = testutil.Must(receipt.IssueErr(signer, task, datamodel.Map{"name": "PutFailed", "message": "the upload failed"}))(t)
	} else {
		rcpt = testutil.Must(receipt.IssueOK(signer, task, &httpcmds.PutOK{Blob: &httpcmds.PutBlob{Digest: digest}}))(t)
	}
	return Conclusion{Invocation: add.slots[slot].putInv, Receipt: rcpt}
}

// putAll concludes every put of a stripe together, slot i reporting
// digests[i], and returns the response.
func (w *stripePutWorld) putAll(t *testing.T, add stripeAddResult, digests []multihash.Multihash) ucan.Container {
	t.Helper()
	conclusions := make([]Conclusion, len(digests))
	for slot, digest := range digests {
		conclusions[slot] = w.put(t, add, slot, digest)
	}
	meta, err := w.conclude.Handler(t.Context(), conclusions)
	require.NoError(t, err)
	return meta
}

// accepted returns the success of the stripe's /stripe/accept receipt in a
// conclude response, which must also be the receipt stored under the task.
func (w *stripePutWorld) accepted(t *testing.T, add stripeAddResult, meta ucan.Container) stripecmds.AcceptOK {
	t.Helper()
	rcpt := w.acceptReceipt(t, add, meta)
	o, x := rcpt.Out().Unpack()
	require.False(t, rcpt.Out().IsErr(), "stripe accept failed: %s", x)
	var ok stripecmds.AcceptOK
	require.NoError(t, ok.UnmarshalCBOR(bytes.NewReader(o)))
	return ok
}

// refused returns the name of the failure of the stripe's /stripe/accept
// receipt in a conclude response.
func (w *stripePutWorld) refused(t *testing.T, add stripeAddResult, meta ucan.Container) string {
	t.Helper()
	rcpt := w.acceptReceipt(t, add, meta)
	_, x := rcpt.Out().Unpack()
	require.True(t, rcpt.Out().IsErr(), "stripe accept succeeded")
	var model edm.ErrorModel
	require.NoError(t, model.UnmarshalCBOR(bytes.NewReader(x)))
	return model.ErrorName
}

func (w *stripePutWorld) acceptReceipt(t *testing.T, add stripeAddResult, meta ucan.Container) ucan.Receipt {
	t.Helper()
	require.NotNil(t, meta, "the response carries the stripe accept receipt")
	task := add.accInv.Task().Link()
	rcpt, ok := meta.Receipt(task)
	require.True(t, ok, "the response carries the stripe accept receipt")
	require.Equal(t, w.uploadService.DID(), rcpt.Issuer())
	stored, err := w.agentStore.GetReceipt(t.Context(), task)
	require.NoError(t, err, "the receipt is stored under its task")
	require.Equal(t, rcpt.Link(), stored.Link())
	// A settled stripe is no longer pending.
	_, err = w.stripes.GetPending(t.Context(), add.inv.Task().Link())
	require.ErrorIs(t, err, stripe.ErrPendingNotFound)
	return rcpt
}

// accepts counts the /blob/accept invocations the nodes received, and
// rejects the allocations they were asked to drop.
func (w *stripePutWorld) accepts() int {
	n := 0
	for _, node := range w.nodes {
		n += len(node.Accepts())
	}
	return n
}

func (w *stripePutWorld) rejects() map[cid.Cid]bool {
	rejected := map[cid.Cid]bool{}
	for _, node := range w.nodes {
		for _, reject := range node.Rejects() {
			rejected[reject.Allocation] = true
		}
	}
	return rejected
}

func TestStripeAccept(t *testing.T) {
	ctx := t.Context()

	t.Run("accepts nothing until every put is concluded, then stores the stripe", func(t *testing.T) {
		w := newStripePutWorld(t, 3)
		add := w.addStripe(t, stripecmds.ReedSolomon(2, 1, 4), 10)
		require.Len(t, add.slots, 3)
		digests := []multihash.Multihash{testutil.RandomMultihash(t), testutil.RandomMultihash(t), testutil.RandomMultihash(t)}

		// One put on its own, then the other two together.
		meta, err := w.conclude.Handler(ctx, []Conclusion{w.put(t, add, 1, digests[1])})
		require.NoError(t, err)
		require.Nil(t, meta)
		pending, err := w.stripes.GetPending(ctx, add.inv.Task().Link())
		require.NoError(t, err)
		require.Nil(t, pending.Pieces[0].Digest)
		require.Equal(t, digests[1], pending.Pieces[1].Digest)
		require.Zero(t, w.accepts(), "nothing is accepted while puts are outstanding")

		meta, err = w.conclude.Handler(ctx, []Conclusion{w.put(t, add, 0, digests[0]), w.put(t, add, 2, digests[2])})
		require.NoError(t, err)
		ok := w.accepted(t, add, meta)

		record := testutil.Must(stripecmds.RecordFor(stripecmds.ReedSolomon(2, 1, 4), 10, digests))(t)
		require.Equal(t, testutil.Must(record.Link())(t), ok.Stripe)
		require.Len(t, ok.Site, 3)
		byLink := map[cid.Cid]ucan.Invocation{}
		for _, inv := range meta.Invocations() {
			byLink[inv.Link()] = inv
		}
		for slot, site := range ok.Site {
			require.NoError(t, checkLocationContent(byLink[site], digests[slot]), "slot %d", slot)
		}

		stored, err := w.stripes.Get(ctx, w.space.DID(), ok.Stripe)
		require.NoError(t, err)
		require.Equal(t, add.inv.Task().Link(), stored.Cause)
		var encoded bytes.Buffer
		require.NoError(t, record.MarshalCBOR(&encoded))
		require.Equal(t, encoded.Bytes(), stored.Record)
		for slot, piece := range stored.Pieces {
			require.Equal(t, add.slots[slot].provider, piece.Provider)
			require.Equal(t, digests[slot], piece.Digest)
			require.Len(t, w.nodes[piece.Provider].Accepts(), 1)
		}

		// A piece is not a blob of the space.
		for _, digest := range digests {
			_, err := w.blobReg.Get(ctx, w.space.DID(), digest)
			require.Error(t, err, "no piece is listed in the space")
		}
		require.Empty(t, w.rejects())

		// Concluding a put again changes nothing.
		meta, err = w.conclude.Handler(ctx, []Conclusion{w.put(t, add, 0, digests[0])})
		require.NoError(t, err)
		require.Nil(t, meta)
		require.Equal(t, 3, w.accepts())
	})

	t.Run("finds the slot of a put without the agent store", func(t *testing.T) {
		w := newStripePutWorld(t, 3)
		add := w.addStripe(t, stripecmds.Copies(3), 1024)
		w.failRead = true
		digest := testutil.RandomMultihash(t)
		w.accepted(t, add, w.putAll(t, add, []multihash.Multihash{digest, digest, digest}))
	})

	t.Run("drops a put for a stripe that is no longer pending", func(t *testing.T) {
		w := newStripePutWorld(t, 3)
		add := w.addStripe(t, stripecmds.Copies(3), 1024)
		w.expire(t, add)

		// The piece is not accepted as a blob of the space either.
		meta, err := w.conclude.Handler(ctx, []Conclusion{w.put(t, add, 0, testutil.RandomMultihash(t))})
		require.NoError(t, err)
		require.Nil(t, meta)
		require.Zero(t, w.accepts())
	})

	t.Run("keeps the first report for a slot", func(t *testing.T) {
		w := newStripePutWorld(t, 3)
		add := w.addStripe(t, stripecmds.Copies(3), 1024)
		first := testutil.RandomMultihash(t)

		for _, digest := range []multihash.Multihash{first, testutil.RandomMultihash(t), nil} {
			_, err := w.conclude.Handler(ctx, []Conclusion{w.put(t, add, 0, digest)})
			require.NoError(t, err)
		}
		pending, err := w.stripes.GetPending(ctx, add.inv.Task().Link())
		require.NoError(t, err)
		require.Equal(t, first, pending.Pieces[0].Digest)
		require.False(t, pending.Pieces[0].Failed)
	})

	t.Run("drops a report that is not for the put issued for the slot", func(t *testing.T) {
		w := newStripePutWorld(t, 3)
		add := w.addStripe(t, stripecmds.ReedSolomon(2, 1, 4), 10)
		// A put of the caller's own, sending to the slot's allocation.
		stranger := testutil.RandomIssuer(t)
		forged := testutil.Must(httpcmds.Put.Invoke(stranger, stranger.DID(), &httpcmds.PutArguments{
			Body:        add.slots[0].putArgs.Body,
			Destination: add.slots[0].putArgs.Destination,
		}))(t)
		forgedRcpt := testutil.Must(receipt.IssueErr(stranger, forged.Task().Link(),
			datamodel.Map{"name": "PutFailed", "message": "the upload failed"}))(t)

		// The issued put, with a receipt signed by another key.
		unsigned := testutil.Must(receipt.IssueErr(stranger, add.slots[1].putInv.Task().Link(),
			datamodel.Map{"name": "PutFailed", "message": "the upload failed"}))(t)

		meta, err := w.conclude.Handler(ctx, []Conclusion{
			{Invocation: forged, Receipt: forgedRcpt},
			{Invocation: add.slots[1].putInv, Receipt: unsigned},
		})
		require.NoError(t, err)
		require.Nil(t, meta)
		pending, err := w.stripes.GetPending(ctx, add.inv.Task().Link())
		require.NoError(t, err)
		for _, piece := range pending.Pieces {
			require.False(t, piece.Failed, "a dropped report fails no slot")
			require.Nil(t, piece.Digest)
		}

		w.accepted(t, add, w.putAll(t, add, []multihash.Multihash{testutil.RandomMultihash(t), testutil.RandomMultihash(t), testutil.RandomMultihash(t)}))
	})

	t.Run("fails with PutFailed when a put failed or reports no usable digest", func(t *testing.T) {
		wrongCode := testutil.Must(multihash.Sum([]byte("data"), multihash.SHA2_512, -1))(t)
		for _, bad := range []multihash.Multihash{nil, wrongCode} {
			w := newStripePutWorld(t, 3)
			add := w.addStripe(t, stripecmds.Copies(3), 1024)
			digest := testutil.RandomMultihash(t)

			meta := w.putAll(t, add, []multihash.Multihash{digest, bad, digest})
			require.Equal(t, stripecmds.PutFailedErrorName, w.refused(t, add, meta))
			require.Zero(t, w.accepts())
			rejected := w.rejects()
			for _, slot := range add.slots {
				require.True(t, rejected[slot.allocInv.Task().Link()], "every allocation is rejected")
			}
		}
	})

	t.Run("fails with DigestMismatch when copies differ", func(t *testing.T) {
		w := newStripePutWorld(t, 3)
		add := w.addStripe(t, stripecmds.Copies(3), 1024)
		digest := testutil.RandomMultihash(t)

		meta := w.putAll(t, add, []multihash.Multihash{digest, digest, testutil.RandomMultihash(t)})
		require.Equal(t, stripecmds.DigestMismatchErrorName, w.refused(t, add, meta))
		require.Zero(t, w.accepts())
		require.Len(t, w.rejects(), 3)
	})

	t.Run("fails with PieceNotAccepted when a node does not accept its piece", func(t *testing.T) {
		for name, breakNode := range map[string]func(*digestlessPiri){
			"refuses":                  func(node *digestlessPiri) { node.refuseAccept = true },
			"commits to other content": func(node *digestlessPiri) { node.claimContent = testutil.RandomMultihash(t) },
		} {
			t.Run(name, func(t *testing.T) {
				w := newStripePutWorld(t, 3)
				add := w.addStripe(t, stripecmds.Copies(3), 1024)
				breakNode(w.nodes[add.slots[1].provider])
				digest := testutil.RandomMultihash(t)

				meta := w.putAll(t, add, []multihash.Multihash{digest, digest, digest})
				require.Equal(t, stripecmds.PieceNotAcceptedErrorName, w.refused(t, add, meta))

				// Only the allocation that was not accepted is rejected.
				rejected := w.rejects()
				require.Len(t, rejected, 1)
				require.True(t, rejected[add.slots[1].allocInv.Task().Link()])

				record := testutil.Must(stripecmds.RecordFor(stripecmds.Copies(3), 1024, []multihash.Multihash{digest, digest, digest}))(t)
				_, err := w.stripes.Get(ctx, w.space.DID(), testutil.Must(record.Link())(t))
				require.ErrorIs(t, err, stripe.ErrStripeNotFound)

				// Every node is asked to release the piece, and shown that
				// the stripe failed: its accept task, which names the accept
				// that made the node's claim, and the failure receipt. It is
				// shown the space's add too, which its allocation names.
				named := map[cid.Cid]bool{}
				for _, accept := range add.accArgs.Accept {
					named[accept.Task] = true
				}
				for node, rels := range w.awaitReleases(t, 3) {
					require.Len(t, rels, 1)
					rel := rels[0]
					require.Equal(t, w.space.DID(), rel.args.Space)
					require.Equal(t, digest, rel.args.Digest)
					require.Equal(t, add.accInv.Task().Link(), rel.args.Cause)
					require.NotNil(t, rel.cause, "the request carries the stripe accept")
					require.Equal(t, stripecmds.Accept.Command, rel.cause.Command())
					require.NotNil(t, rel.receipt, "the request carries the receipt of the stripe accept")
					require.True(t, rel.receipt.Out().IsErr())
					require.Equal(t, w.uploadService.DID(), rel.receipt.Issuer())
					require.Empty(t, rel.record)
					require.NotNil(t, rel.add, "the request carries the stripe add the piece was allocated for")
					require.Equal(t, add.inv.Link(), rel.add.Link())
					for _, accept := range w.nodes[node].Accepts() {
						require.True(t, named[accept.task], "the stripe accept names the task the node accepted with")
					}
				}
			})
		}
	})

	t.Run("fails with PieceNotAccepted, and releases what was accepted, when a node stays out of reach", func(t *testing.T) {
		w := newStripePutWorld(t, 3)
		add := w.addStripe(t, stripecmds.Copies(3), 1024)
		down := w.nodes[add.slots[2].provider]
		down.unavailable.Store(1 << 20)
		digest := testutil.RandomMultihash(t)

		// The other two nodes accept, and the stripe stays pending. The
		// conclusion does not wait for it.
		conclusions := make([]Conclusion, 3)
		for slot := range conclusions {
			conclusions[slot] = w.put(t, add, slot, digest)
		}
		short, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		meta, err := w.conclude.Handler(short, conclusions)
		require.NoError(t, err)
		require.Nil(t, meta)
		_, err = w.stripes.GetPending(ctx, add.inv.Task().Link())
		require.NoError(t, err)

		// Every attempt of the task the puts caused is brought forward
		// until the stripe is given up on, well before its deadline. The
		// older task on the subject is the deadline, which is left to its
		// own time.
		subject := taskqueue.StripeSubject(add.inv.Task().Link())
		var due map[string][]taskrunner.TaskID
		require.Eventually(t, func() bool {
			due, err = w.runner.Pending(ctx, taskqueue.Stripe, []string{subject}, taskrunner.WithActions(stripetask.ActionAccept))
			require.NoError(t, err)
			return len(due[subject]) == 2
		}, 10*time.Second, 50*time.Millisecond, "the deadline and the task the puts caused")
		var rcpt ucan.Receipt
		require.Eventually(t, func() bool {
			require.NoError(t, w.runner.ExpediteTasks(ctx, taskqueue.Stripe, due[subject][1]))
			rcpt, err = w.agentStore.GetReceipt(ctx, add.accInv.Task().Link())
			if err != nil {
				return false
			}
			// The receipt is written before the task commits the stripe
			// as settled.
			_, err = w.stripes.GetPending(ctx, add.inv.Task().Link())
			return errors.Is(err, stripe.ErrPendingNotFound)
		}, 60*time.Second, 100*time.Millisecond, "the stripe is given up on")
		require.Equal(t, stripecmds.PieceNotAcceptedErrorName,
			w.refused(t, add, container.New(container.WithReceipts(rcpt))))

		// Every node is asked to release the piece, the two that accepted
		// and the one that may have, and shown the failure.
		down.unavailable.Store(0)
		for _, rels := range w.awaitReleases(t, 3) {
			require.Len(t, rels, 1)
			rel := rels[0]
			require.Equal(t, digest, rel.args.Digest)
			require.Equal(t, add.accInv.Task().Link(), rel.args.Cause)
			require.NotNil(t, rel.receipt, "the request carries the receipt of the stripe accept")
			require.Equal(t, rcpt.Link(), rel.receipt.Link())
			require.NotNil(t, rel.add, "the request carries the stripe add the piece was allocated for")
		}
	})

	t.Run("fails with StripeExists, and releases what was accepted, when another add stores the stripe between attempts", func(t *testing.T) {
		w := newStripePutWorld(t, 6)
		first := w.addStripe(t, stripecmds.Copies(3), 1024)
		down := w.nodes[first.slots[2].provider]
		down.unavailable.Store(1 << 20)
		digest := testutil.RandomMultihash(t)
		digests := []multihash.Multihash{digest, digest, digest}

		// Two nodes accept, the third is out of reach, and the stripe
		// stays pending.
		conclusions := make([]Conclusion, 3)
		for slot := range conclusions {
			conclusions[slot] = w.put(t, first, slot, digest)
		}
		short, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		meta, err := w.conclude.Handler(short, conclusions)
		require.NoError(t, err)
		require.Nil(t, meta)

		// The same data is added again, to nodes that can be reached, and
		// stored.
		var second stripeAddResult
		for range 20 {
			second = w.addStripe(t, stripecmds.Copies(3), 1024)
			reachable := true
			for _, slot := range second.slots {
				reachable = reachable && slot.provider != first.slots[2].provider
			}
			if reachable {
				break
			}
		}
		held := w.accepted(t, second, w.putAll(t, second, digests))

		// The first stripe's next attempt finds the space holds the stripe.
		subject := taskqueue.StripeSubject(first.inv.Task().Link())
		var rcpt ucan.Receipt
		require.Eventually(t, func() bool {
			_, err := w.runner.Expedite(ctx, taskqueue.Stripe, subject, stripetask.ActionAccept)
			require.NoError(t, err)
			rcpt, err = w.agentStore.GetReceipt(ctx, first.accInv.Task().Link())
			if err != nil {
				return false
			}
			// The receipt is written before the task commits the stripe
			// as settled.
			_, err = w.stripes.GetPending(ctx, first.inv.Task().Link())
			return errors.Is(err, stripe.ErrPendingNotFound)
		}, 60*time.Second, 100*time.Millisecond, "the first stripe is settled")
		require.Equal(t, stripecmds.StripeExistsErrorName,
			w.refused(t, first, container.New(container.WithReceipts(rcpt))))

		// The first stripe's nodes are asked to release the piece, but for
		// the ones the stored stripe has its pieces on.
		stored, err := w.stripes.Get(ctx, w.space.DID(), held.Stripe)
		require.NoError(t, err)
		require.Equal(t, second.inv.Task().Link(), stored.Cause)
		relied := map[did.DID]bool{}
		for _, slot := range second.slots {
			relied[slot.provider] = true
		}
		want := 0
		for _, slot := range first.slots {
			if !relied[slot.provider] {
				want++
			}
		}
		require.NotZero(t, want)
		down.unavailable.Store(0)
		for node, rels := range w.awaitReleases(t, want) {
			require.False(t, relied[node], "a node the stored stripe relies on keeps its claim")
			require.Len(t, rels, 1)
			require.Equal(t, first.accInv.Task().Link(), rels[0].args.Cause)
			require.NotNil(t, rels[0].receipt)
			require.Equal(t, rcpt.Link(), rels[0].receipt.Link())
		}
	})

	t.Run("tries again when a node cannot be reached", func(t *testing.T) {
		w := newStripePutWorld(t, 3)
		add := w.addStripe(t, stripecmds.Copies(3), 1024)
		w.nodes[add.slots[2].provider].unavailable.Store(1)
		digest := testutil.RandomMultihash(t)

		meta := w.putAll(t, add, []multihash.Multihash{digest, digest, digest})
		ok := w.accepted(t, add, meta)
		_, err := w.stripes.Get(ctx, w.space.DID(), ok.Stripe)
		require.NoError(t, err)
		require.Empty(t, w.rejects())
	})

	t.Run("fails with StripeExpired at the deadline when puts are outstanding", func(t *testing.T) {
		w := newStripePutWorld(t, 3)
		add := w.addStripe(t, stripecmds.Copies(3), 1024)
		_, err := w.conclude.Handler(ctx, []Conclusion{w.put(t, add, 0, testutil.RandomMultihash(t))})
		require.NoError(t, err)

		w.expire(t, add)
		rcpt, err := w.agentStore.GetReceipt(ctx, add.accInv.Task().Link())
		require.NoError(t, err)
		meta := container.New(container.WithReceipts(rcpt))
		require.Equal(t, stripecmds.StripeExpiredErrorName, w.refused(t, add, meta))
		require.Zero(t, w.accepts())
		rejected := w.rejects()
		for _, slot := range add.slots {
			require.True(t, rejected[slot.allocInv.Task().Link()], "every allocation is rejected")
		}

		// A put concluded afterwards finds no stripe to record against.
		late, err := w.conclude.Handler(ctx, []Conclusion{w.put(t, add, 1, testutil.RandomMultihash(t))})
		require.NoError(t, err)
		require.Nil(t, late)
		require.Zero(t, w.accepts())
	})

	t.Run("expires a stripe whose add was never answered", func(t *testing.T) {
		w := newStripePutWorld(t, 3)
		// The response is lost, and with it the record of the add's receipt
		// and of the tasks it issued.
		w.dropResponse = true
		add := w.addStripe(t, stripecmds.Copies(3), 1024)
		_, err := w.agentStore.GetReceipt(ctx, add.inv.Task().Link())
		require.ErrorIs(t, err, agent.ErrReceiptNotFound)

		w.expire(t, add)
		_, err = w.stripes.GetPending(ctx, add.inv.Task().Link())
		require.ErrorIs(t, err, stripe.ErrPendingNotFound)
		require.Len(t, w.rejects(), 3)
	})

	t.Run("leaves a stored stripe alone at its deadline", func(t *testing.T) {
		w := newStripePutWorld(t, 3)
		add := w.addStripe(t, stripecmds.Copies(3), 1024)
		digest := testutil.RandomMultihash(t)
		ok := w.accepted(t, add, w.putAll(t, add, []multihash.Multihash{digest, digest, digest}))

		w.expire(t, add)
		_, err := w.stripes.Get(ctx, w.space.DID(), ok.Stripe)
		require.NoError(t, err)
		require.Empty(t, w.rejects())
		w.accepted(t, add, container.New(container.WithReceipts(testutil.Must(w.agentStore.GetReceipt(ctx, add.accInv.Task().Link()))(t))))
	})

	t.Run("answers an add delivered again after the stripe settled", func(t *testing.T) {
		w := newStripePutWorld(t, 3)
		// The response is lost, and with it the record of the add's receipt.
		w.dropResponse = true
		first := w.addStripe(t, stripecmds.Copies(3), 1024)
		digest := testutil.RandomMultihash(t)
		ok := w.accepted(t, first, w.putAll(t, first, []multihash.Multihash{digest, digest, digest}))

		req := execution.NewRequest(ctx, first.inv)
		res := testutil.Must(execution.NewResponse(first.inv.Task().Link(), execution.WithIssuer(w.uploadService)))(t)
		require.NoError(t, w.add.Handler([]execution.Batch{{Request: req, Response: res}}))
		addOK := testutil.Must(stripecmds.Add.Unpack(res.Receipt()))(t)
		require.Equal(t, first.accInv.Task().Link(), addOK.Site.Task)

		// The answer carries the tasks first issued, each put's receipt, and
		// the stripe's outcome with the location commitments it names.
		meta := res.Metadata()
		byLink := map[cid.Cid]ucan.Invocation{}
		for _, inv := range meta.Invocations() {
			byLink[inv.Link()] = inv
		}
		for _, slot := range first.slots {
			require.Contains(t, byLink, slot.putInv.Link(), "the answer carries each put")
			_, found := meta.Receipt(slot.putInv.Task().Link())
			require.True(t, found, "the answer carries each put receipt")
		}
		require.Equal(t, ok, w.accepted(t, first, meta))
		for _, site := range ok.Site {
			require.NoError(t, checkLocationContent(byLink[site], digest))
		}
		total := 0
		for _, n := range w.allocations() {
			total += n
		}
		require.Equal(t, 3, total, "nothing is allocated twice")
	})

	t.Run("forgets a settled stripe once it is no longer kept", func(t *testing.T) {
		w := newStripePutWorld(t, 3)
		first := w.addStripe(t, stripecmds.Copies(3), 1024)
		digest := testutil.RandomMultihash(t)
		w.accepted(t, first, w.putAll(t, first, []multihash.Multihash{digest, digest, digest}))

		subject := taskqueue.StripeSubject(first.inv.Task().Link())
		due, err := w.runner.Expedite(ctx, taskqueue.Stripe, subject, stripetask.ActionForget)
		require.NoError(t, err)
		require.Len(t, due[subject], 1, "a settled stripe is forgotten once")
		_, err = w.runner.Wait(ctx, taskqueue.Stripe, due[subject][0])
		require.NoError(t, err)

		// Nothing is left to answer the add with, so it is allocated anew.
		again := w.send(t, first.inv)
		require.NotEqual(t, first.accInv.Task().Link(), again.accInv.Task().Link())

		// The deadline of the stripe that was forgotten is still queued. It
		// is not the new stripe's deadline, and leaves it pending.
		var stale taskrunner.TaskID
		require.NoError(t, w.pool.QueryRow(ctx, `SELECT id FROM `+taskrunner.TasksTable("public", taskqueue.Stripe)+
			` WHERE subject = $1 AND action = $2 AND state = 'pending' ORDER BY created ASC LIMIT 1`,
			subject, stripetask.ActionAccept).Scan(&stale))
		require.NoError(t, w.runner.ExpediteTasks(ctx, taskqueue.Stripe, stale))
		_, err = w.runner.Wait(ctx, taskqueue.Stripe, stale)
		require.NoError(t, err)
		_, err = w.stripes.GetPending(ctx, again.inv.Task().Link())
		require.NoError(t, err, "the new stripe is still pending")

		// Nor is a task queued to accept or to forget the first stripe one
		// for the new stripe, which settles and is kept.
		run := func(action string, args interface{ MarshalCBOR(io.Writer) error }) []byte {
			var buf bytes.Buffer
			require.NoError(t, args.MarshalCBOR(&buf))
			out, err := w.runner.Run(ctx, taskrunner.Spec{Queue: taskqueue.Stripe, Subject: subject, Action: action, Args: buf.Bytes()})
			require.NoError(t, err)
			return out
		}
		old := first.accInv.Task().Link().String()
		run(stripetask.ActionAccept, &stripetask.AcceptArgs{Expire: true, Accept: old})
		_, err = w.stripes.GetPending(ctx, again.inv.Task().Link())
		require.NoError(t, err, "the new stripe is still pending")

		w.accepted(t, again, w.putAll(t, again, []multihash.Multihash{digest, digest, digest}))
		require.Empty(t, run(stripetask.ActionAccept, &stripetask.AcceptArgs{Accept: old}),
			"a task for the first stripe is not answered with the new stripe's outcome")
		require.NotEmpty(t, run(stripetask.ActionAccept, &stripetask.AcceptArgs{Accept: again.accInv.Task().Link().String()}))
		run(stripetask.ActionForget, &stripetask.ForgetArgs{Accept: old})
		var kept int
		require.NoError(t, w.pool.QueryRow(ctx, `SELECT count(*) FROM stripe_pending WHERE task = $1`, subject).Scan(&kept))
		require.Equal(t, 1, kept, "the new stripe's row is kept")
	})

	t.Run("answers an add delivered again with the receipt of a put that failed", func(t *testing.T) {
		w := newStripePutWorld(t, 3)
		first := w.addStripe(t, stripecmds.Copies(3), 1024)
		_, err := w.conclude.Handler(ctx, []Conclusion{w.put(t, first, 0, nil)})
		require.NoError(t, err)

		req := execution.NewRequest(ctx, first.inv)
		res := testutil.Must(execution.NewResponse(first.inv.Task().Link(), execution.WithIssuer(w.uploadService)))(t)
		require.NoError(t, w.add.Handler([]execution.Batch{{Request: req, Response: res}}))
		rcpt, found := res.Metadata().Receipt(first.slots[0].putInv.Task().Link())
		require.True(t, found, "the answer carries the failed put's receipt")
		require.True(t, rcpt.Out().IsErr())
	})

	t.Run("keeps the stripe a space already holds", func(t *testing.T) {
		// Six nodes, so the second add has nodes the first did not use.
		w := newStripePutWorld(t, 6)
		digest := testutil.RandomMultihash(t)
		digests := []multihash.Multihash{digest, digest, digest}

		first := w.addStripe(t, stripecmds.Copies(3), 1024)
		firstMeta := w.putAll(t, first, digests)
		held := w.accepted(t, first, firstMeta)

		// A request that carries the first stripe's receipt without the
		// commitments it names is stored like any other, and the agent
		// index then finds the receipt in that message alone.
		redelivered := container.New(container.WithReceipts(w.acceptReceipt(t, first, firstMeta)))
		require.NoError(t, w.agentStore.Write(ctx, redelivered, agent.Index(redelivered)))
		w.replaced = map[cid.Cid]ucan.Container{first.accInv.Task().Link(): redelivered}

		second := w.addStripe(t, stripecmds.Copies(3), 1024)
		require.NotEqual(t, first.inv.Task().Link(), second.inv.Task().Link())
		meta := w.putAll(t, second, digests)
		again := w.accepted(t, second, meta)

		// The receipt names the stripe and the locations the space holds.
		require.Equal(t, held, again)
		byLink := map[cid.Cid]ucan.Invocation{}
		for _, inv := range meta.Invocations() {
			byLink[inv.Link()] = inv
		}
		for _, site := range again.Site {
			require.NoError(t, checkLocationContent(byLink[site], digest))
		}

		// None of the new pieces is accepted, and their allocations are
		// rejected.
		require.Equal(t, 3, w.accepts())
		rejected := w.rejects()
		require.Len(t, rejected, 3)
		for _, slot := range second.slots {
			require.True(t, rejected[slot.allocInv.Task().Link()])
		}
		stored, err := w.stripes.Get(ctx, w.space.DID(), held.Stripe)
		require.NoError(t, err)
		require.Equal(t, first.inv.Task().Link(), stored.Cause)
		for slot, piece := range stored.Pieces {
			require.Equal(t, first.slots[slot].provider, piece.Provider)
		}
	})
}

func TestStripeRemove(t *testing.T) {
	ctx := t.Context()
	// store adds a copies stripe of three and concludes its puts.
	store := func(t *testing.T, w *stripePutWorld, digest multihash.Multihash) (stripeAddResult, stripecmds.AcceptOK) {
		t.Helper()
		add := w.addStripe(t, stripecmds.Copies(3), 1024)
		return add, w.accepted(t, add, w.putAll(t, add, []multihash.Multihash{digest, digest, digest}))
	}

	t.Run("removes the stripe and releases every piece", func(t *testing.T) {
		w := newStripePutWorld(t, 3)
		digest := testutil.RandomMultihash(t)
		add, ok := store(t, w, digest)
		stored, err := w.stripes.Get(ctx, w.space.DID(), ok.Stripe)
		require.NoError(t, err)

		inv, rcpt := w.removeStripe(t, w.space, ok.Stripe)
		require.False(t, rcpt.Out().IsErr())
		_, err = w.stripes.Get(ctx, w.space.DID(), ok.Stripe)
		require.ErrorIs(t, err, stripe.ErrStripeNotFound)

		// Each node is shown the removal, its proof and the stripe record.
		released := w.awaitReleases(t, 3)
		for _, slot := range add.slots {
			rels := released[slot.provider]
			require.Len(t, rels, 1)
			require.Equal(t, w.space.DID(), rels[0].args.Space)
			require.Equal(t, digest, rels[0].args.Digest)
			require.Equal(t, inv.Task().Link(), rels[0].args.Cause)
			require.NotNil(t, rels[0].cause, "the request carries the %s invocation", stripecmds.Remove.Command)
			require.Equal(t, inv.Link(), rels[0].cause.Link())
			require.GreaterOrEqual(t, rels[0].proofs, 2, "the request carries the proof of the removal")
			require.Equal(t, stored.Record, rels[0].record)
			var record stripecmds.Record
			require.NoError(t, record.UnmarshalCBOR(bytes.NewReader(rels[0].record)))
			require.Equal(t, ok.Stripe, testutil.Must(record.Link())(t))
		}

		// Removing it again succeeds and queues no release.
		_, rcpt = w.removeStripe(t, w.space, ok.Stripe)
		require.False(t, rcpt.Out().IsErr())
		w.awaitReleases(t, 3)
	})

	t.Run("succeeds for a stripe the space does not hold", func(t *testing.T) {
		w := newStripePutWorld(t, 3)
		_, ok := store(t, w, testutil.RandomMultihash(t))

		_, rcpt := w.removeStripe(t, w.space, testutil.RandomCID(t))
		require.False(t, rcpt.Out().IsErr())
		// Another space removing the same link leaves this space's stripe.
		_, rcpt = w.removeStripe(t, w.unrouted, ok.Stripe)
		require.False(t, rcpt.Out().IsErr())

		require.Empty(t, w.releases())
		_, err := w.stripes.Get(ctx, w.space.DID(), ok.Stripe)
		require.NoError(t, err)
	})

	t.Run("tries a release again when its node cannot be reached", func(t *testing.T) {
		w := newStripePutWorld(t, 3)
		add, ok := store(t, w, testutil.RandomMultihash(t))
		w.nodes[add.slots[0].provider].unavailable.Store(1)

		_, rcpt := w.removeStripe(t, w.space, ok.Stripe)
		require.False(t, rcpt.Out().IsErr())
		_, err := w.stripes.Get(ctx, w.space.DID(), ok.Stripe)
		require.ErrorIs(t, err, stripe.ErrStripeNotFound, "the removal does not wait for the nodes")
		w.awaitReleases(t, 3)
	})

	t.Run("stores a stripe afresh after it was removed", func(t *testing.T) {
		w := newStripePutWorld(t, 3)
		digest := testutil.RandomMultihash(t)
		_, first := store(t, w, digest)
		w.removeStripe(t, w.space, first.Stripe)

		add, second := store(t, w, digest)
		require.Equal(t, first.Stripe, second.Stripe)
		require.Equal(t, 6, w.accepts(), "the pieces are accepted again")
		stored, err := w.stripes.Get(ctx, w.space.DID(), second.Stripe)
		require.NoError(t, err)
		require.Equal(t, add.inv.Task().Link(), stored.Cause)
		require.Empty(t, w.rejects())
	})
}

func TestStripeReferences(t *testing.T) {
	ctx := t.Context()
	// store adds a copies stripe of three of size bytes and concludes its
	// puts. With three nodes, every stripe has a piece on each.
	store := func(t *testing.T, w *stripePutWorld, size uint64, digest multihash.Multihash) stripecmds.AcceptOK {
		t.Helper()
		add := w.addStripe(t, stripecmds.Copies(3), size)
		return w.accepted(t, add, w.putAll(t, add, []multihash.Multihash{digest, digest, digest}))
	}

	t.Run("releases a piece two stripes share when the last one is removed", func(t *testing.T) {
		w := newStripePutWorld(t, 3)
		digest := testutil.RandomMultihash(t)
		first := store(t, w, 1024, digest)
		second := store(t, w, 2048, digest)
		require.NotEqual(t, first.Stripe, second.Stripe)

		w.removeStripe(t, w.space, first.Stripe)
		w.releasesDone(t, digest)
		require.Empty(t, w.releases(), "the other stripe relies on every claim")

		inv, _ := w.removeStripe(t, w.space, second.Stripe)
		for _, rels := range w.awaitReleases(t, 3) {
			require.Len(t, rels, 1)
			require.Equal(t, inv.Task().Link(), rels[0].args.Cause)
		}
	})

	t.Run("leaves the claim a blob relies on", func(t *testing.T) {
		w := newStripePutWorld(t, 3)
		digest := testutil.RandomMultihash(t)
		add := w.addStripe(t, stripecmds.Copies(3), 1024)
		ok := w.accepted(t, add, w.putAll(t, add, []multihash.Multihash{digest, digest, digest}))
		shared := add.slots[0].provider
		w.registerBlob(t, shared, digest)

		w.removeStripe(t, w.space, ok.Stripe)
		released := w.awaitReleases(t, 2)
		w.releasesDone(t, digest)
		require.Empty(t, released[shared], "the blob's node keeps its claim")
		require.Len(t, w.releases(), 2)

		// The blob's removal releases it.
		require.False(t, w.removeBlob(t, digest).Out().IsErr())
		require.Len(t, w.releases()[shared], 1)
	})

	t.Run("leaves the claim a piece relies on when the blob is removed", func(t *testing.T) {
		w := newStripePutWorld(t, 3)
		digest := testutil.RandomMultihash(t)
		add := w.addStripe(t, stripecmds.Copies(3), 1024)
		ok := w.accepted(t, add, w.putAll(t, add, []multihash.Multihash{digest, digest, digest}))
		w.registerBlob(t, add.slots[0].provider, digest)

		require.False(t, w.removeBlob(t, digest).Out().IsErr())
		_, err := w.blobReg.Get(ctx, w.space.DID(), digest)
		require.Error(t, err, "the blob is removed from the space")
		require.Empty(t, w.releases(), "the stripe's piece relies on the claim")

		// The stripe's removal releases all three.
		w.removeStripe(t, w.space, ok.Stripe)
		w.awaitReleases(t, 3)
	})
	t.Run("leaves the claim a replica of a blob relies on", func(t *testing.T) {
		w := newStripePutWorld(t, 3)
		digest := testutil.RandomMultihash(t)
		add := w.addStripe(t, stripecmds.Copies(3), 1024)
		ok := w.accepted(t, add, w.putAll(t, add, []multihash.Multihash{digest, digest, digest}))
		// The blob's primary copy is on a node with no piece. Of its
		// replicas, one that transferred and one that failed are on nodes
		// with a piece.
		w.registerBlob(t, testutil.RandomDID(t), digest)
		live, failed := add.slots[0].provider, add.slots[1].provider
		require.NoError(t, w.replicas.Add(ctx, w.space.DID(), digest, live, replica.Transferred, testutil.RandomCID(t)))
		require.NoError(t, w.replicas.Add(ctx, w.space.DID(), digest, failed, replica.Failed, testutil.RandomCID(t)))

		w.removeStripe(t, w.space, ok.Stripe)
		released := w.awaitReleases(t, 2)
		w.releasesDone(t, digest)
		require.Empty(t, released[live], "the replica's node keeps its claim")
		require.Len(t, released[failed], 1, "a replica that failed relies on nothing")
		require.Len(t, w.releases(), 2)
	})

	t.Run("leaves every claim when the node of a blob cannot be told", func(t *testing.T) {
		w := newStripePutWorld(t, 3)
		digest := testutil.RandomMultihash(t)
		add := w.addStripe(t, stripecmds.Copies(3), 1024)
		ok := w.accepted(t, add, w.putAll(t, add, []multihash.Multihash{digest, digest, digest}))
		// The blob is listed, and the receipt of its add is not to be found.
		require.NoError(t, w.blobReg.Register(ctx, w.space.DID(), blobcmds.Blob{Digest: digest, Size: 1024}, testutil.RandomCID(t)))

		w.removeStripe(t, w.space, ok.Stripe)
		w.releasesDone(t, digest)
		require.Empty(t, w.releases())
	})

	// concludeAll concludes every put of a stripe in the background, each
	// reporting digest, and returns what yields the response.
	concludeAll := func(t *testing.T, w *stripePutWorld, add stripeAddResult, digest multihash.Multihash) func() ucan.Container {
		t.Helper()
		conclusions := make([]Conclusion, len(add.slots))
		for slot := range add.slots {
			conclusions[slot] = w.put(t, add, slot, digest)
		}
		var meta ucan.Container
		var err error
		done := make(chan struct{})
		go func() {
			defer close(done)
			meta, err = w.conclude.Handler(ctx, conclusions)
		}()
		return func() ucan.Container {
			<-done
			require.NoError(t, err)
			return meta
		}
	}
	// gateNodes holds every request for cmd at its node until the returned
	// gate is closed, and signals entered for each one held.
	gateNodes := func(w *stripePutWorld, cmd ucan.Command) (entered chan struct{}, gate chan struct{}) {
		entered, gate = make(chan struct{}, 16), make(chan struct{})
		for _, node := range w.nodes {
			node.before = func(got ucan.Command) {
				if got == cmd {
					entered <- struct{}{}
					<-gate
				}
			}
		}
		return entered, gate
	}

	t.Run("a release waits for an accept of the same piece to finish", func(t *testing.T) {
		w := newStripePutWorld(t, 3)
		digest := testutil.RandomMultihash(t)
		first := store(t, w, 1024, digest)

		// A second stripe with the same pieces is being accepted.
		add := w.addStripe(t, stripecmds.Copies(3), 2048)
		entered, gate := gateNodes(w, blobcmds.Accept.Command)
		response := concludeAll(t, w, add, digest)
		<-entered

		// The first stripe is removed meanwhile. Its releases wait: run now,
		// they would find no other stripe and release the claims the second
		// stripe is about to rely on.
		w.removeStripe(t, w.space, first.Stripe)
		require.Never(t, func() bool { return len(w.releases()) > 0 }, 500*time.Millisecond, 20*time.Millisecond)

		close(gate)
		second := w.accepted(t, add, response())
		w.releasesDone(t, digest)
		require.Empty(t, w.releases(), "the second stripe relies on every claim")
		_, err := w.stripes.Get(ctx, w.space.DID(), second.Stripe)
		require.NoError(t, err)
	})

	t.Run("an accept waits for a release of the same piece to finish", func(t *testing.T) {
		w := newStripePutWorld(t, 3)
		digest := testutil.RandomMultihash(t)
		first := store(t, w, 1024, digest)
		require.Equal(t, 3, w.accepts())

		// The first stripe is removed, and its releases are at their nodes.
		entered, gate := gateNodes(w, blobcmds.Release.Command)
		w.removeStripe(t, w.space, first.Stripe)
		<-entered

		// A second stripe with the same pieces has its puts concluded
		// meanwhile. No node is asked to accept: an accept now could be
		// undone by the release that is still in flight.
		add := w.addStripe(t, stripecmds.Copies(3), 2048)
		response := concludeAll(t, w, add, digest)
		require.Never(t, func() bool { return w.accepts() > 3 }, 500*time.Millisecond, 20*time.Millisecond)

		close(gate)
		second := w.accepted(t, add, response())
		require.Equal(t, 6, w.accepts())
		for _, rels := range w.awaitReleases(t, 3) {
			require.Len(t, rels, 1, "only the first stripe's claim was released, before the accept")
		}
		_, err := w.stripes.Get(ctx, w.space.DID(), second.Stripe)
		require.NoError(t, err)
	})

	t.Run("leaves a claim a stripe that is being accepted relies on", func(t *testing.T) {
		w := newStripePutWorld(t, 3)
		digest := testutil.RandomMultihash(t)
		first := store(t, w, 1024, digest)

		// A second stripe with the same pieces is part accepted: one of its
		// nodes cannot be reached, and is tried again later.
		add := w.addStripe(t, stripecmds.Copies(3), 2048)
		w.nodes[add.slots[2].provider].unavailable.Store(2)
		response := concludeAll(t, w, add, digest)
		require.Eventually(t, func() bool { return w.accepts() > 3 }, 10*time.Second, 10*time.Millisecond)

		// The first stripe is removed between the attempts. Its releases
		// run, and leave the claims the second stripe's nodes accepted for.
		w.removeStripe(t, w.space, first.Stripe)
		w.releasesDone(t, digest)
		require.Empty(t, w.releases())

		second := w.accepted(t, add, response())
		require.Empty(t, w.releases())
		_, err := w.stripes.Get(ctx, w.space.DID(), second.Stripe)
		require.NoError(t, err)
	})
}
