package handlers

import (
	"testing"

	httpcmds "github.com/fil-forge/libforge/commands/http"
	stripecmds "github.com/fil-forge/libforge/commands/stripe"
	"github.com/fil-forge/libforge/taskrunner"
	"github.com/fil-forge/sprue/internal/testutil"
	blob_registry "github.com/fil-forge/sprue/pkg/store/blob_registry/memory"
	metrics_store "github.com/fil-forge/sprue/pkg/store/metrics/memory"
	spacediff_store "github.com/fil-forge/sprue/pkg/store/space_diff/memory"
	pgstripe "github.com/fil-forge/sprue/pkg/store/stripe/postgres"
	"github.com/fil-forge/sprue/pkg/stripetask"
	"github.com/fil-forge/sprue/pkg/taskqueue"
	"github.com/fil-forge/ucantone/ipld/datamodel"
	"github.com/fil-forge/ucantone/ucan"
	"github.com/fil-forge/ucantone/ucan/receipt"
	"github.com/multiformats/go-multihash"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
)

// stripePutWorld is a stripeWorld on Postgres, with the task queues running
// and the handler that concludes puts.
type stripePutWorld struct {
	*stripeWorld
	blobReg  *blob_registry.Store
	conclude ConclusionHandler
}

func newStripePutWorld(t *testing.T) *stripePutWorld {
	t.Helper()
	logger := zaptest.NewLogger(t)
	pool := testutil.CreatePostgres(t)
	runner, err := taskrunner.New(pool, taskrunner.Options{Schema: "public", Queues: taskqueue.Queues(), Logger: logger})
	require.NoError(t, err)
	tasks, err := stripetask.New(runner)
	require.NoError(t, err)
	require.NoError(t, runner.Migrate(t.Context()))
	require.NoError(t, runner.Start(t.Context()))
	t.Cleanup(func() { _ = runner.Stop(t.Context()) })

	w := &stripePutWorld{
		stripeWorld: newStripeWorldOn(t, pgstripe.New(pool), 3, 1),
		blobReg:     blob_registry.New(spacediff_store.New(), metrics_store.NewSpaceStore(), metrics_store.New()),
	}
	w.conclude = NewHTTPPutConcludeHandler(w.router, w.nodeProvider, w.agentStore, w.blobReg, tasks, logger)
	return w
}

// put is the conclusion of slot's /http/put, reporting digest. A nil digest
// is a put that failed.
func (w *stripePutWorld) put(t *testing.T, add stripeAddResult, slot int, digest multihash.Multihash) Conclusion {
	t.Helper()
	signer := testutil.Must(deriveDID(add.inv.Task().Link().Hash()))(t)
	task := add.slots[slot].putInv.Task().Link()
	var rcpt ucan.Receipt
	if digest == nil {
		rcpt = testutil.Must(receipt.IssueErr(signer, task, datamodel.Map{"name": "PutFailed", "message": "the upload failed"}))(t)
	} else {
		rcpt = testutil.Must(receipt.IssueOK(signer, task, &httpcmds.PutOK{Blob: &httpcmds.PutBlob{Digest: digest}}))(t)
	}
	return Conclusion{Invocation: add.slots[slot].putInv, Receipt: rcpt}
}

// accepts counts the /blob/accept invocations the nodes received.
func (w *stripePutWorld) accepts() int {
	n := 0
	for _, node := range w.nodes {
		n += len(node.Accepts())
	}
	return n
}

func TestStripePuts(t *testing.T) {
	copies := stripecmds.Copies(3)

	t.Run("records each concluded put against its slot and accepts nothing", func(t *testing.T) {
		w := newStripePutWorld(t)
		add := w.addStripe(t, copies, 1024)
		require.Len(t, add.slots, 3)
		digests := []multihash.Multihash{testutil.RandomMultihash(t), testutil.RandomMultihash(t), testutil.RandomMultihash(t)}

		// One put on its own, then the other two together.
		meta, err := w.conclude.Handler(t.Context(), []Conclusion{w.put(t, add, 1, digests[1])})
		require.NoError(t, err)
		require.Nil(t, meta)
		pending, err := w.stripes.GetPending(t.Context(), add.inv.Task().Link())
		require.NoError(t, err)
		require.False(t, pending.Complete())
		require.Nil(t, pending.Pieces[0].Digest)
		require.Equal(t, digests[1], pending.Pieces[1].Digest)

		_, err = w.conclude.Handler(t.Context(), []Conclusion{w.put(t, add, 0, digests[0]), w.put(t, add, 2, digests[2])})
		require.NoError(t, err)
		pending, err = w.stripes.GetPending(t.Context(), add.inv.Task().Link())
		require.NoError(t, err)
		require.True(t, pending.Complete())
		for slot, piece := range pending.Pieces {
			require.Equal(t, digests[slot], piece.Digest)
			require.False(t, piece.Failed)
		}

		// A piece is not a blob of the space.
		require.Zero(t, w.accepts(), "no piece is accepted as a blob")
		for _, digest := range digests {
			_, err := w.blobReg.Get(t.Context(), w.space.DID(), digest)
			require.Error(t, err, "no piece is listed in the space")
		}
	})

	t.Run("keeps the first report for a slot", func(t *testing.T) {
		w := newStripePutWorld(t)
		add := w.addStripe(t, copies, 1024)
		first := testutil.RandomMultihash(t)

		for _, digest := range []multihash.Multihash{first, testutil.RandomMultihash(t), nil} {
			_, err := w.conclude.Handler(t.Context(), []Conclusion{w.put(t, add, 0, digest)})
			require.NoError(t, err)
		}
		pending, err := w.stripes.GetPending(t.Context(), add.inv.Task().Link())
		require.NoError(t, err)
		require.Equal(t, first, pending.Pieces[0].Digest)
		require.False(t, pending.Pieces[0].Failed)
	})

	t.Run("records a failed put and a put with no usable digest as failed", func(t *testing.T) {
		w := newStripePutWorld(t)
		add := w.addStripe(t, copies, 1024)
		wrongCode := testutil.Must(multihash.Sum([]byte("data"), multihash.SHA2_512, -1))(t)

		_, err := w.conclude.Handler(t.Context(), []Conclusion{w.put(t, add, 0, nil), w.put(t, add, 1, wrongCode)})
		require.NoError(t, err)
		pending, err := w.stripes.GetPending(t.Context(), add.inv.Task().Link())
		require.NoError(t, err)
		require.True(t, pending.Pieces[0].Failed)
		require.True(t, pending.Pieces[1].Failed)
		require.Nil(t, pending.Pieces[1].Digest)
		require.False(t, pending.Pieces[2].Failed)
		require.False(t, pending.Complete())
		require.Zero(t, w.accepts())
	})
}
