package handlers

import (
	"bytes"
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/fil-forge/libforge/attestation/didmailto"
	blobcmds "github.com/fil-forge/libforge/commands/blob"
	httpcmds "github.com/fil-forge/libforge/commands/http"
	stripecmds "github.com/fil-forge/libforge/commands/stripe"
	"github.com/fil-forge/libforge/identity"
	"github.com/fil-forge/libforge/taskrunner"
	"github.com/fil-forge/sprue/internal/testutil"
	"github.com/fil-forge/sprue/pkg/httpput"
	"github.com/fil-forge/sprue/pkg/piriclient"
	"github.com/fil-forge/sprue/pkg/provisioning"
	"github.com/fil-forge/sprue/pkg/routing"
	"github.com/fil-forge/sprue/pkg/store"
	"github.com/fil-forge/sprue/pkg/store/agent"
	agent_store "github.com/fil-forge/sprue/pkg/store/agent/memory"
	blob_registry "github.com/fil-forge/sprue/pkg/store/blob_registry/memory"
	consumer_store "github.com/fil-forge/sprue/pkg/store/consumer/memory"
	metrics_store "github.com/fil-forge/sprue/pkg/store/metrics/memory"
	replica_store "github.com/fil-forge/sprue/pkg/store/replica/memory"
	routingpolicy "github.com/fil-forge/sprue/pkg/store/routing_policy"
	routing_policy_store "github.com/fil-forge/sprue/pkg/store/routing_policy/memory"
	spacediff_store "github.com/fil-forge/sprue/pkg/store/space_diff/memory"
	storage_provider_store "github.com/fil-forge/sprue/pkg/store/storage_provider/memory"
	"github.com/fil-forge/sprue/pkg/store/stripe"
	pgstripe "github.com/fil-forge/sprue/pkg/store/stripe/postgres"
	subscription_store "github.com/fil-forge/sprue/pkg/store/subscription/memory"
	"github.com/fil-forge/sprue/pkg/stripetask"
	"github.com/fil-forge/sprue/pkg/taskqueue"
	"github.com/fil-forge/ucantone/did"
	"github.com/fil-forge/ucantone/execution"
	"github.com/fil-forge/ucantone/server"
	"github.com/fil-forge/ucantone/ucan"
	"github.com/fil-forge/ucantone/ucan/container"
	"github.com/fil-forge/ucantone/ucan/delegation"
	"github.com/fil-forge/ucantone/ucan/invocation"
	"github.com/ipfs/go-cid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/multiformats/go-multihash"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
)

// stripeWorld is an upload service whose space has a routing policy of
// storage nodes in enclosures.
type stripeWorld struct {
	uploadService identity.Identity
	nodes         map[did.DID]*digestlessPiri
	enclosure     map[did.DID]string
	space         ucan.Issuer
	// unrouted is a provisioned space with no routing policy.
	unrouted     ucan.Issuer
	agentStore   *agent_store.Store
	stripes      stripe.Store
	add          server.Route
	router       *routing.Service
	nodeProvider piriclient.Provider
	blobReg      *blob_registry.Store
	replicas     *replica_store.Store
	// pool is the Postgres the stripe tables and task queues are in.
	pool *pgxpool.Pool
	// runner runs tasks, the stripe tasks.
	runner *taskrunner.Runner
	tasks  *stripetask.Tasks
	// dropResponse leaves the response to a /stripe/add out of the agent
	// store, as when the server fails to write it.
	dropResponse bool
	// failWrite, when set, fails the write of an agent message it returns
	// true for.
	failWrite func(msg ucan.Container) bool
	// failRead makes the agent store fail every lookup of invocations.
	failRead bool
	// replaced holds, by task, the one message the agent index finds for the
	// task once a later write has replaced its entry, as the index on
	// Postgres does.
	replaced map[cid.Cid]ucan.Container
}

// flakyAgentStore is the world's agent store with the writes it is told to
// fail, and the index entries it is told were replaced.
type flakyAgentStore struct {
	agent.Store
	w *stripeWorld
}

func (s flakyAgentStore) Write(ctx context.Context, msg ucan.Container, index []agent.IndexEntry) error {
	if s.w.failWrite != nil && s.w.failWrite(msg) {
		return fmt.Errorf("agent store is down")
	}
	return s.Store.Write(ctx, msg, index)
}

func (s flakyAgentStore) GetInvocations(ctx context.Context, tasks []cid.Cid) (map[cid.Cid]ucan.Invocation, error) {
	if s.w.failRead {
		return nil, fmt.Errorf("agent store is down")
	}
	return s.Store.GetInvocations(ctx, tasks)
}

func (s flakyAgentStore) List(ctx context.Context, task cid.Cid, options ...agent.ListOption) (store.Page[ucan.Container], error) {
	if msg, ok := s.w.replaced[task]; ok {
		return store.Page[ucan.Container]{Results: []ucan.Container{msg}}, nil
	}
	return s.Store.List(ctx, task, options...)
}

// newStripeWorld starts perEnclosure storage nodes in each of enclosures
// enclosures, and points the space at a policy that spreads stripes across
// them. The stripe tasks run on Postgres.
func newStripeWorld(t *testing.T, enclosures, perEnclosure int) *stripeWorld {
	t.Helper()
	pool := testPostgres(t)
	logger := zaptest.NewLogger(t)
	uploadService := testutil.WebService
	w := &stripeWorld{
		uploadService: uploadService,
		nodes:         map[did.DID]*digestlessPiri{},
		enclosure:     map[did.DID]string{},
		space:         testutil.RandomIssuer(t),
		unrouted:      testutil.RandomIssuer(t),
		agentStore:    agent_store.New(),
		pool:          pool,
		stripes:       pgstripe.New(pool),
		blobReg:       blob_registry.New(spacediff_store.New(), metrics_store.NewSpaceStore(), metrics_store.New()),
		replicas:      replica_store.New(),
	}

	consumerStore := consumer_store.New()
	account := testutil.Must(didmailto.New("alice@example.com"))(t)
	require.NoError(t, consumerStore.Add(t.Context(), uploadService.DID(), w.space.DID(), account, "sub-1", testutil.RandomCID(t)))
	require.NoError(t, consumerStore.Add(t.Context(), uploadService.DID(), w.unrouted.DID(), account, "sub-2", testutil.RandomCID(t)))
	provisioningSvc := provisioning.NewService([]did.DID{uploadService.DID()}, consumerStore, subscription_store.New())

	spStore := storage_provider_store.New()
	policies := routing_policy_store.New()
	paths := map[did.DID][]string{}
	var candidates []did.DID
	for e := range enclosures {
		for d := range perEnclosure {
			node := newDigestlessPiri(t, uploadService)
			node.expires = time.Now().Add(time.Hour).Unix()
			id := node.provider.DID()
			var proofs []ucan.Delegation
			for _, cmd := range []ucan.Command{blobcmds.Allocate.Command, blobcmds.Accept.Command, blobcmds.Reject.Command, blobcmds.Release.Command} {
				proofs = append(proofs, testutil.Must(delegation.Delegate(
					node.provider, uploadService.DID(), id, cmd, delegation.WithNoExpiration()))(t))
			}
			require.NoError(t, spStore.Add(t.Context(), id, *node.url, 100, nil,
				container.New(container.WithDelegations(proofs...))))

			name := fmt.Sprintf("enc-%d", e)
			paths[id] = []string{"us-east", "site-1", name, fmt.Sprintf("disk-%d", d)}
			w.nodes[id] = node
			w.enclosure[id] = name
			candidates = append(candidates, id)
		}
	}
	level := uint64(2)
	policy := testutil.RandomDID(t)
	require.NoError(t, policies.SetCandidates(t.Context(), policy, candidates, testutil.RandomCID(t), routingpolicy.WithFailureDomains(paths, &level)))
	require.NoError(t, policies.SetSpacePolicy(t.Context(), w.space.DID(), policy, testutil.RandomCID(t)))

	router := routing.NewService(spStore, policies, logger)
	nodeProvider := piriclient.NewProvider(uploadService, logger)
	w.router, w.nodeProvider = router, nodeProvider

	agentStore := flakyAgentStore{w.agentStore, w}
	runner, err := taskrunner.New(pool, taskrunner.Options{Schema: "public", Queues: taskqueue.Queues(taskqueue.Workers{}), Logger: logger})
	require.NoError(t, err)
	w.tasks, err = stripetask.New(runner, uploadService, router, nodeProvider, agentStore, w.blobReg, w.replicas, logger)
	require.NoError(t, err)
	require.NoError(t, runner.Migrate(t.Context()))
	require.NoError(t, runner.Start(t.Context()))
	t.Cleanup(func() { _ = runner.Stop(context.WithoutCancel(t.Context())) })
	w.runner = runner
	w.add = NewStripeAddHandler(provisioningSvc, w.tasks, logger)
	return w
}

// stripeSlotResult is the tasks of one slot in a /stripe/add response.
type stripeSlotResult struct {
	provider did.DID
	allocInv ucan.Invocation
	putInv   ucan.Invocation
	putArgs  httpcmds.PutArguments
}

// stripeAddResult is a /stripe/add's receipt and, for a success, the tasks of
// each slot in slot order.
type stripeAddResult struct {
	inv     ucan.Invocation
	receipt ucan.Receipt
	// accInv is the /stripe/accept invocation the receipt promises.
	accInv  ucan.Invocation
	accArgs stripecmds.AcceptArguments
	slots   []stripeSlotResult
}

func (w *stripeWorld) invoke(t *testing.T, space did.DID, args *stripecmds.AddArguments, opts ...invocation.Option) ucan.Invocation {
	t.Helper()
	opts = append(opts, invocation.WithAudience(w.uploadService.DID()))
	return testutil.Must(stripecmds.Add.Invoke(testutil.Alice, space, args, opts...))(t)
}

// addStripe sends a /stripe/add for the world's space.
func (w *stripeWorld) addStripe(t *testing.T, scheme stripecmds.Scheme, size uint64, opts ...invocation.Option) stripeAddResult {
	t.Helper()
	return w.send(t, w.invoke(t, w.space.DID(), &stripecmds.AddArguments{Scheme: scheme, Size: size, DigestCode: multihash.SHA2_256}, opts...))
}

// send executes a /stripe/add and persists the response as the server does.
func (w *stripeWorld) send(t *testing.T, inv ucan.Invocation) stripeAddResult {
	t.Helper()
	req := execution.NewRequest(t.Context(), inv)
	res := testutil.Must(execution.NewResponse(inv.Task().Link(), execution.WithIssuer(w.uploadService)))(t)
	require.NoError(t, w.add.Handler([]execution.Batch{{Request: req, Response: res}}))

	out := stripeAddResult{inv: inv, receipt: res.Receipt()}
	var invs []ucan.Invocation
	var rcpts []ucan.Receipt
	if meta := res.Metadata(); meta != nil {
		invs, rcpts = meta.Invocations(), meta.Receipts()
	}
	msg := container.New(
		container.WithInvocations(append([]ucan.Invocation{inv}, invs...)...),
		container.WithReceipts(append([]ucan.Receipt{res.Receipt()}, rcpts...)...),
	)
	if !w.dropResponse {
		require.NoError(t, w.agentStore.Write(t.Context(), msg, agent.Index(msg)))
	}
	if res.Receipt().Out().IsErr() {
		return out
	}

	byTask := map[cid.Cid]ucan.Invocation{}
	for _, i := range invs {
		byTask[i.Task().Link()] = i
	}
	addOK := testutil.Must(stripecmds.Add.Unpack(res.Receipt()))(t)
	out.accInv = byTask[addOK.Site.Task]
	require.NotNil(t, out.accInv, "the response carries the promised stripe accept")
	require.NoError(t, out.accArgs.UnmarshalCBOR(bytes.NewReader(out.accInv.ArgumentsBytes())))
	for _, accept := range out.accArgs.Accept {
		acceptInv := byTask[accept.Task]
		require.NotNil(t, acceptInv, "the response carries the accept of each slot")
		var acceptArgs blobcmds.AcceptArguments
		require.NoError(t, acceptArgs.UnmarshalCBOR(bytes.NewReader(acceptInv.ArgumentsBytes())))
		slot := stripeSlotResult{putInv: byTask[acceptArgs.Put.Task]}
		require.NotNil(t, slot.putInv, "the response carries each put")
		require.NoError(t, slot.putArgs.UnmarshalCBOR(bytes.NewReader(slot.putInv.ArgumentsBytes())))
		slot.allocInv = byTask[slot.putArgs.Destination.Task]
		require.NotNil(t, slot.allocInv, "the response carries each allocation")
		_, ok := res.Metadata().Receipt(slot.allocInv.Task().Link())
		require.True(t, ok, "the response carries each allocation receipt")
		slot.provider = slot.allocInv.Subject()
		out.slots = append(out.slots, slot)
	}
	return out
}

// allocations returns how many allocations every node received, by node.
func (w *stripeWorld) allocations() map[did.DID]int {
	counts := map[did.DID]int{}
	for id, node := range w.nodes {
		if n := len(node.Allocates()); n > 0 {
			counts[id] = n
		}
	}
	return counts
}

func (w *stripeWorld) perEnclosure(slots []stripeSlotResult) map[string]int {
	counts := map[string]int{}
	for _, slot := range slots {
		counts[w.enclosure[slot.provider]]++
	}
	return counts
}

func TestStripeAdd(t *testing.T) {
	t.Run("allocates a Reed-Solomon stripe's pieces and defers the accepts", func(t *testing.T) {
		w := newStripeWorld(t, 3, 2)
		// 10 bytes in cells of 4 give data pieces of 6 and 4 bytes, and a
		// parity piece as long as the longer.
		add := w.addStripe(t, stripecmds.ReedSolomon(2, 1, 4), 10)
		require.Len(t, add.slots, 3)
		require.Equal(t, map[string]int{"enc-0": 1, "enc-1": 1, "enc-2": 1}, w.perEnclosure(add.slots))

		cause := add.inv.Task().Link()
		key := testutil.Must(httpput.Key(cause.Hash()))(t)
		destinations := map[cid.Cid]bool{}
		for i, size := range []uint64{6, 4, 6} {
			slot := add.slots[i]
			allocs := w.nodes[slot.provider].Allocates()
			require.Len(t, allocs, 1, "one allocation to a node")
			_, hasDigest := allocs[0].Blob.Digest()
			require.False(t, hasDigest, "the allocation names no digest")
			require.Equal(t, uint64(multihash.SHA2_256), allocs[0].Blob.DigestCode())
			require.Equal(t, size, allocs[0].Blob.Size(), "slot %d", i)
			require.Equal(t, cause, allocs[0].Cause)
			require.Equal(t, w.space.DID(), allocs[0].Space)

			require.Equal(t, key.DID(), slot.putInv.Issuer(), "every put key derives from the add task")
			require.Equal(t, size, slot.putArgs.Body.Size())
			require.False(t, destinations[slot.putArgs.Destination.Task], "each put names its own allocation")
			destinations[slot.putArgs.Destination.Task] = true
			require.Empty(t, w.nodes[slot.provider].Accepts(), "nothing is accepted before the puts are concluded")
		}

		require.Equal(t, stripecmds.Accept.Command, add.accInv.Command())
		require.Equal(t, w.uploadService.DID(), add.accInv.Issuer(), "the upload service issues the stripe accept")
		require.Equal(t, w.uploadService.DID(), add.accInv.Subject(), "and runs it itself")
		require.Equal(t, w.space.DID(), add.accArgs.Space)

		pending, err := w.stripes.GetPending(t.Context(), cause)
		require.NoError(t, err)
		require.Equal(t, w.space.DID(), pending.Space)
		require.Equal(t, stripecmds.ReedSolomon(2, 1, 4), pending.Scheme)
		require.EqualValues(t, 10, pending.Size)
		require.Len(t, pending.Pieces, 3)
		for i, piece := range pending.Pieces {
			require.Equal(t, add.slots[i].provider, piece.Provider, "slot %d", i)
			require.Nil(t, piece.Digest)
		}
		require.WithinDuration(t, time.Now().Add(time.Hour+stripetask.AcceptGrace), pending.Deadline, time.Minute)
	})

	t.Run("allocates a whole copy to each of c enclosures", func(t *testing.T) {
		w := newStripeWorld(t, 4, 1)
		add := w.addStripe(t, stripecmds.Copies(3), 1024)
		require.Len(t, add.slots, 3)
		enclosures := w.perEnclosure(add.slots)
		require.Len(t, enclosures, 3)
		for _, slot := range add.slots {
			require.EqualValues(t, 1024, slot.putArgs.Body.Size())
		}
	})

	t.Run("replaces only the node that fails its allocation", func(t *testing.T) {
		w := newStripeWorld(t, 3, 2)
		var refused did.DID
		for id, node := range w.nodes {
			if w.enclosure[id] == "enc-1" && refused == did.Undef {
				node.refuse = true
				refused = id
			}
		}
		// The refusing node is chosen for some adds and not for others.
		for range 8 {
			add := w.addStripe(t, stripecmds.ReedSolomon(2, 1, 4), 10)
			require.Len(t, add.slots, 3)
			require.Equal(t, map[string]int{"enc-0": 1, "enc-1": 1, "enc-2": 1}, w.perEnclosure(add.slots))
			for _, slot := range add.slots {
				require.NotEqual(t, refused, slot.provider)
			}
		}
		// A node that took its allocation was never asked for another in the
		// same add: 8 adds of 3 slots made 24 allocations that succeeded.
		total := 0
		for id, n := range w.allocations() {
			if id != refused {
				total += n
			}
		}
		require.Equal(t, 24, total)
	})

	t.Run("fails when the nodes run out and rejects the allocations it made", func(t *testing.T) {
		w := newStripeWorld(t, 3, 1)
		for _, node := range w.nodes {
			node.refuse = true
			break
		}
		add := w.addStripe(t, stripecmds.ReedSolomon(2, 1, 4), 10)
		require.Equal(t, routing.CandidateUnavailableErrorName, failureName(t, add.receipt))
		_, err := w.stripes.GetPending(t.Context(), add.inv.Task().Link())
		require.ErrorIs(t, err, stripe.ErrPendingNotFound)

		rejected := 0
		for _, node := range w.nodes {
			if node.refuse {
				require.Empty(t, node.Rejects(), "a node that allocated nothing has nothing to reject")
				continue
			}
			require.Len(t, node.Allocates(), 1)
			require.Len(t, node.Rejects(), 1, "the node is told to drop its allocation")
			rejected++
		}
		require.Equal(t, 2, rejected)

		// The same add is tried again when it is sent again, and is not
		// answered with its earlier failure.
		for _, node := range w.nodes {
			node.refuse = false
		}
		again := w.send(t, add.inv)
		require.False(t, again.receipt.Out().IsErr())
		_, err = w.stripes.GetPending(t.Context(), add.inv.Task().Link())
		require.NoError(t, err)
	})

	t.Run("refuses an add that does not expire, or not soon enough", func(t *testing.T) {
		w := newStripeWorld(t, 3, 1)
		args := &stripecmds.AddArguments{Scheme: stripecmds.Copies(3), Size: 1024, DigestCode: multihash.SHA2_256}
		for name, opt := range map[string]invocation.Option{
			"no expiry": invocation.WithNoExpiration(),
			"a day":     invocation.WithExpiration(ucan.UnixTimestamp(time.Now().Add(24 * time.Hour).Unix())),
		} {
			add := w.send(t, w.invoke(t, w.space.DID(), args, opt))
			require.Equal(t, stripecmds.InvalidExpirationErrorName, failureName(t, add.receipt), name)
		}
		for _, node := range w.nodes {
			require.Empty(t, node.Allocates(), "nothing is allocated for an add that is refused")
		}

		add := w.send(t, w.invoke(t, w.space.DID(), args,
			invocation.WithExpiration(ucan.UnixTimestamp(time.Now().Add(stripetask.MaxAddValidity).Unix()))))
		require.False(t, add.receipt.Out().IsErr())
	})

	t.Run("reports a digest code no node supports", func(t *testing.T) {
		w := newStripeWorld(t, 3, 1)
		for _, node := range w.nodes {
			node.unsupported = true
		}
		add := w.addStripe(t, stripecmds.ReedSolomon(2, 1, 4), 10)
		require.Equal(t, blobcmds.UnsupportedDigestCodeErrorName, failureName(t, add.receipt))
	})

	t.Run("reports no node to spare when a node fails without refusing the digest code", func(t *testing.T) {
		w := newStripeWorld(t, 3, 1)
		first := true
		for _, node := range w.nodes {
			// One node fails for a reason of its own, which says nothing
			// about the digest code.
			node.refuse, node.unsupported = first, !first
			first = false
		}
		add := w.addStripe(t, stripecmds.ReedSolomon(2, 1, 4), 10)
		require.Equal(t, routing.CandidateUnavailableErrorName, failureName(t, add.receipt))
	})

	t.Run("reports no node to spare when one node supports the digest code and another does not", func(t *testing.T) {
		w := newStripeWorld(t, 3, 1)
		for _, node := range w.nodes {
			node.unsupported = true
			break
		}
		add := w.addStripe(t, stripecmds.ReedSolomon(2, 1, 4), 10)
		require.Equal(t, routing.CandidateUnavailableErrorName, failureName(t, add.receipt))
	})

	t.Run("rejects an allocation it could not record", func(t *testing.T) {
		w := newStripeWorld(t, 3, 2)
		// The record of one node's allocation fails once.
		var mu sync.Mutex
		var lost did.DID
		w.failWrite = func(msg ucan.Container) bool {
			mu.Lock()
			defer mu.Unlock()
			for _, inv := range msg.Invocations() {
				if inv.Command() == blobcmds.Allocate.Command && lost == did.Undef {
					lost = inv.Subject()
					return true
				}
			}
			return false
		}
		add := w.addStripe(t, stripecmds.ReedSolomon(2, 1, 4), 10)
		require.Len(t, add.slots, 3)

		require.NotEqual(t, did.Undef, lost)
		require.Len(t, w.nodes[lost].Allocates(), 1)
		require.Len(t, w.nodes[lost].Rejects(), 1, "the node is told to drop the allocation that was not recorded")
		for _, slot := range add.slots {
			require.NotEqual(t, lost, slot.provider)
		}
	})

	t.Run("reports no node to spare when the one allocation made could not be recorded", func(t *testing.T) {
		w := newStripeWorld(t, 3, 1)
		// One node supports the digest code, and its allocation is lost.
		var supports *digestlessPiri
		for _, node := range w.nodes {
			if supports == nil {
				supports = node
				continue
			}
			node.unsupported = true
		}
		w.failWrite = func(msg ucan.Container) bool {
			for _, inv := range msg.Invocations() {
				if inv.Command() == blobcmds.Allocate.Command {
					return true
				}
			}
			return false
		}
		add := w.addStripe(t, stripecmds.ReedSolomon(2, 1, 4), 10)
		require.Equal(t, routing.CandidateUnavailableErrorName, failureName(t, add.receipt),
			"a node took the piece, so the digest code is supported")
		require.Len(t, supports.Rejects(), 1)
	})

	t.Run("rejects an allocation that has no address to send to", func(t *testing.T) {
		w := newStripeWorld(t, 3, 1)
		var addressless *digestlessPiri
		for _, node := range w.nodes {
			node.noAddress = true
			addressless = node
			break
		}
		add := w.addStripe(t, stripecmds.ReedSolomon(2, 1, 4), 10)
		require.Equal(t, routing.CandidateUnavailableErrorName, failureName(t, add.receipt))
		require.Len(t, addressless.Allocates(), 1)
		require.Len(t, addressless.Rejects(), 1, "the node is told to drop the allocation that cannot be used")
	})

	t.Run("does not run an add later whose caller gave up waiting for its turn", func(t *testing.T) {
		w := newStripeWorld(t, 3, 2)
		// The first delivery holds the stripe's turn while its nodes answer.
		entered, gate := make(chan struct{}, 16), make(chan struct{})
		for _, node := range w.nodes {
			node.before = func(cmd ucan.Command) {
				if cmd == blobcmds.Allocate.Command {
					entered <- struct{}{}
					<-gate
				}
			}
		}
		inv := w.invoke(t, w.space.DID(), &stripecmds.AddArguments{
			Scheme: stripecmds.ReedSolomon(2, 1, 4), Size: 10, DigestCode: multihash.SHA2_256,
		})
		var first stripeAddResult
		done := make(chan struct{})
		go func() {
			defer close(done)
			first = w.send(t, inv)
		}()
		<-entered

		// The second delivery gives up while it waits.
		ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		defer cancel()
		res := testutil.Must(execution.NewResponse(inv.Task().Link(), execution.WithIssuer(w.uploadService)))(t)
		_ = w.add.Handler([]execution.Batch{{Request: execution.NewRequest(ctx, inv), Response: res}})
		require.Error(t, ctx.Err())

		var cancelled int
		require.NoError(t, w.pool.QueryRow(t.Context(), `SELECT count(*) FROM `+taskrunner.TasksTable("public", taskqueue.Stripe)+
			` WHERE action = $1 AND state = 'cancelled'`, stripetask.ActionAllocate).Scan(&cancelled))
		require.Equal(t, 1, cancelled, "the add that was given up on is cancelled")

		close(gate)
		<-done
		require.Len(t, first.slots, 3)
	})

	t.Run("answers a repeated add with its first result", func(t *testing.T) {
		w := newStripeWorld(t, 3, 2)
		first := w.addStripe(t, stripecmds.ReedSolomon(2, 1, 4), 10)
		again := w.send(t, first.inv)
		require.Len(t, again.slots, 3)
		require.Equal(t, first.accInv.Link(), again.accInv.Link())
		for i := range first.slots {
			require.Equal(t, first.slots[i].putInv.Link(), again.slots[i].putInv.Link())
			require.Equal(t, first.slots[i].allocInv.Link(), again.slots[i].allocInv.Link())
		}
		total := 0
		for _, n := range w.allocations() {
			total += n
		}
		require.Equal(t, 3, total, "nothing is allocated twice")
	})

	t.Run("answers a repeated add whose first answer was never recorded", func(t *testing.T) {
		w := newStripeWorld(t, 3, 2)
		// The response is lost, and with it the record of the add's receipt.
		w.dropResponse = true
		first := w.addStripe(t, stripecmds.ReedSolomon(2, 1, 4), 10)
		_, err := w.agentStore.GetReceipt(t.Context(), first.inv.Task().Link())
		require.ErrorIs(t, err, agent.ErrReceiptNotFound)

		again := w.send(t, first.inv)
		require.Len(t, again.slots, 3)
		require.Equal(t, first.accInv.Link(), again.accInv.Link())
		for i := range first.slots {
			require.Equal(t, first.slots[i].putInv.Link(), again.slots[i].putInv.Link())
			require.Equal(t, first.slots[i].allocInv.Link(), again.slots[i].allocInv.Link())
		}
		total := 0
		for _, n := range w.allocations() {
			total += n
		}
		require.Equal(t, 3, total, "nothing is allocated twice")
	})
}

// The same invocation delivered twice at once is one add: both deliveries get
// the same result, and only one set of allocations is kept.
func TestStripeAddTwiceAtOnce(t *testing.T) {
	w := newStripeWorld(t, 3, 2)
	for round := range 10 {
		inv := w.invoke(t, w.space.DID(), &stripecmds.AddArguments{
			Scheme: stripecmds.ReedSolomon(2, 1, 4), Size: 10, DigestCode: multihash.SHA2_256,
		})
		var wg sync.WaitGroup
		results := make([]stripeAddResult, 2)
		for i := range results {
			wg.Go(func() { results[i] = w.send(t, inv) })
		}
		wg.Wait()

		for _, result := range results {
			require.False(t, result.receipt.Out().IsErr())
			require.Len(t, result.slots, 3)
		}
		require.Equal(t, results[0].accInv.Link(), results[1].accInv.Link())
		for i := range results[0].slots {
			require.Equal(t, results[0].slots[i].putInv.Link(), results[1].slots[i].putInv.Link())
			require.Equal(t, results[0].slots[i].allocInv.Link(), results[1].slots[i].allocInv.Link())
		}

		made := 0
		for _, node := range w.nodes {
			made += len(node.Allocates())
			require.Empty(t, node.Rejects())
		}
		require.Equal(t, 3*(round+1), made, "one delivery of each add allocates")
	}
}

func TestStripeAddRefusals(t *testing.T) {
	sha256 := uint64(multihash.SHA2_256)
	tests := []struct {
		name string
		// enclosures is the number of one-node enclosures in the policy.
		enclosures int
		args       stripecmds.AddArguments
		opts       []invocation.Option
		// unrouted sends the add to the space with no routing policy.
		unrouted bool
		want     string
	}{
		{name: "no nonce", enclosures: 3, opts: []invocation.Option{invocation.WithNoNonce()},
			args: stripecmds.AddArguments{Scheme: stripecmds.ReedSolomon(2, 1, 4), Size: 10, DigestCode: sha256},
			want: stripecmds.MissingNonceErrorName},
		{name: "no data pieces", enclosures: 3,
			args: stripecmds.AddArguments{Scheme: stripecmds.ReedSolomon(0, 1, 4), Size: 10, DigestCode: sha256},
			want: stripecmds.InvalidSchemeErrorName},
		{name: "no parity pieces", enclosures: 3,
			args: stripecmds.AddArguments{Scheme: stripecmds.ReedSolomon(2, 0, 4), Size: 10, DigestCode: sha256},
			want: stripecmds.InvalidSchemeErrorName},
		{name: "more pieces than the code allows", enclosures: 3,
			args: stripecmds.AddArguments{Scheme: stripecmds.ReedSolomon(200, 57, 4), Size: 1000, DigestCode: sha256},
			want: stripecmds.InvalidSchemeErrorName},
		{name: "no copies", enclosures: 3,
			args: stripecmds.AddArguments{Scheme: stripecmds.Copies(0), Size: 10, DigestCode: sha256},
			want: stripecmds.InvalidSchemeErrorName},
		{name: "too many copies", enclosures: 3,
			args: stripecmds.AddArguments{Scheme: stripecmds.Copies(257), Size: 10, DigestCode: sha256},
			want: stripecmds.InvalidSchemeErrorName},
		{name: "nothing to store", enclosures: 3,
			args: stripecmds.AddArguments{Scheme: stripecmds.Copies(3), Size: 0, DigestCode: sha256},
			want: stripecmds.InvalidSizeErrorName},
		{name: "a data piece left empty", enclosures: 3,
			args: stripecmds.AddArguments{Scheme: stripecmds.ReedSolomon(2, 1, 4), Size: 4, DigestCode: sha256},
			want: stripecmds.InvalidSizeErrorName},
		{name: "a piece larger than a node accepts", enclosures: 3,
			args: stripecmds.AddArguments{Scheme: stripecmds.Copies(3), Size: blobcmds.MaxBlobSize + 1, DigestCode: sha256},
			want: stripecmds.PieceTooLargeErrorName},
		{name: "a digest code other than SHA2-256", enclosures: 3,
			args: stripecmds.AddArguments{Scheme: stripecmds.ReedSolomon(2, 1, 4), Size: 10, DigestCode: multihash.SHA2_512},
			want: blobcmds.UnsupportedDigestCodeErrorName},
		{name: "a space with no routing policy", enclosures: 3, unrouted: true,
			args: stripecmds.AddArguments{Scheme: stripecmds.ReedSolomon(2, 1, 4), Size: 10, DigestCode: sha256},
			want: routing.NoRoutingPolicyErrorName},
		{name: "too few enclosures for the scheme", enclosures: 2,
			args: stripecmds.AddArguments{Scheme: stripecmds.ReedSolomon(2, 1, 4), Size: 10, DigestCode: sha256},
			want: routing.InsufficientFailureDomainsErrorName},
		{name: "too few enclosures for the copies", enclosures: 2,
			args: stripecmds.AddArguments{Scheme: stripecmds.Copies(3), Size: 10, DigestCode: sha256},
			want: routing.InsufficientFailureDomainsErrorName},
	}
	// A refusal leaves nothing behind, so the cases with as many enclosures
	// share a world.
	worlds := map[int]*stripeWorld{}
	for _, tc := range tests {
		if worlds[tc.enclosures] == nil {
			worlds[tc.enclosures] = newStripeWorld(t, tc.enclosures, 1)
		}
		w := worlds[tc.enclosures]
		t.Run(tc.name, func(t *testing.T) {
			space := w.space.DID()
			if tc.unrouted {
				space = w.unrouted.DID()
			}
			add := w.send(t, w.invoke(t, space, &tc.args, tc.opts...))
			require.Equal(t, tc.want, failureName(t, add.receipt))
			require.Empty(t, w.allocations(), "nothing is allocated")
			_, err := w.stripes.GetPending(t.Context(), add.inv.Task().Link())
			require.ErrorIs(t, err, stripe.ErrPendingNotFound)
		})
	}
}
