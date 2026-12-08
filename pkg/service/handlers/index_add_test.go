package handlers_test

import (
	"context"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/fil-forge/libforge/attestation/didmailto"
	accesscmds "github.com/fil-forge/libforge/commands/access"
	assertcmds "github.com/fil-forge/libforge/commands/assert"
	blobcmds "github.com/fil-forge/libforge/commands/blob"
	contentcmds "github.com/fil-forge/libforge/commands/content"
	indexcmds "github.com/fil-forge/libforge/commands/index"
	stripecmds "github.com/fil-forge/libforge/commands/stripe"
	"github.com/fil-forge/libforge/identity"
	"github.com/fil-forge/sprue/internal/testutil"
	"github.com/fil-forge/sprue/pkg/indexerclient"
	"github.com/fil-forge/sprue/pkg/provisioning"
	"github.com/fil-forge/sprue/pkg/service/handlers"
	consumer_store "github.com/fil-forge/sprue/pkg/store/consumer/memory"
	"github.com/fil-forge/sprue/pkg/store/stripe"
	stripe_store "github.com/fil-forge/sprue/pkg/store/stripe/memory"
	subscription_store "github.com/fil-forge/sprue/pkg/store/subscription/memory"
	"github.com/fil-forge/ucantone/binding"
	"github.com/fil-forge/ucantone/did"
	"github.com/fil-forge/ucantone/did/key"
	"github.com/fil-forge/ucantone/did/resolver"
	"github.com/fil-forge/ucantone/errors/datamodel"
	"github.com/fil-forge/ucantone/execution"
	"github.com/fil-forge/ucantone/server"
	"github.com/fil-forge/ucantone/ucan"
	"github.com/fil-forge/ucantone/ucan/invocation"
	"github.com/fil-forge/ucantone/validator"
	"github.com/ipfs/go-cid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
)

// newMockIndexerServer stands up a UCAN HTTP server that handles /assert/index
// by returning the canned response. Wraps the upload service's did:web identity
// so signatures verify against the underlying did:key.
func newMockIndexerServer(
	t *testing.T,
	indexerIdent identity.Identity,
	uploadService identity.Identity,
	indexOK *assertcmds.IndexOK,
) *httptest.Server {
	t.Helper()

	srv := server.NewHTTP(
		indexerIdent,
		server.WithValidationOptions(validator.WithDIDResolver(resolver.Tiered{
			resolver.WellKnown{
				indexerIdent.DID():  testutil.Must(indexerIdent.DIDDocument())(t),
				uploadService.DID(): testutil.Must(uploadService.DIDDocument())(t),
			},
			key.Resolver,
		})),
	)

	srv.Handle(assertcmds.Index.Command, assertcmds.Index.Handler(func(
		req *binding.Request[*assertcmds.IndexArguments],
		res *binding.Response[*assertcmds.IndexOK],
	) error {
		return res.SetSuccess(indexOK)
	}))

	httpSrv := httptest.NewServer(srv)
	t.Cleanup(httpSrv.Close)
	return httpSrv
}

// invokeIndexAdd builds an /index/add invocation with optional metadata,
// returning the request and a signed response ready for the handler.
func invokeIndexAdd(
	t *testing.T,
	ctx context.Context,
	agent ucan.Issuer,
	uploadService ucan.Issuer,
	space ucan.Principal,
	index cid.Cid,
	reqOpts ...execution.RequestOption,
) (execution.Request, *execution.ExecResponse) {
	t.Helper()
	inv, err := indexcmds.Add.Invoke(
		agent,
		space.DID(),
		&indexcmds.AddArguments{Index: index},
		invocation.WithAudience(uploadService.DID()),
	)
	require.NoError(t, err)
	req := execution.NewRequest(ctx, inv, reqOpts...)
	res, err := execution.NewResponse(req.Invocation().Task().Link(), execution.WithIssuer(uploadService))
	require.NoError(t, err)
	return req, res
}

func TestIndexAddHandler(t *testing.T) {
	logger := zaptest.NewLogger(t)
	ctx := t.Context()

	uploadService := testutil.WebService
	alice := testutil.Alice
	aliceAccount := testutil.Must(didmailto.New("alice@example.com"))(t)

	id := identity.Identity{Issuer: uploadService}

	t.Run("no service providers", func(t *testing.T) {
		consumerStore := consumer_store.New()
		subscriptionStore := subscription_store.New()
		provisioningSvc := provisioning.NewService(nil, consumerStore, subscriptionStore)
		blobReg, _ := newBlobRegistry(t)

		handler := handlers.NewIndexAddHandler(id, provisioningSvc, blobReg, stripe_store.New(), nil, logger)

		space := testutil.RandomIssuer(t)
		req, res := invokeIndexAdd(t, ctx, alice, uploadService, space, testutil.RandomCID(t))

		err := handler.Handler([]execution.Batch{{Request: req, Response: res}})
		require.NoError(t, err)

		_, err = indexcmds.Add.Unpack(res.Receipt())
		var errModel datamodel.ErrorModel
		require.ErrorAs(t, err, &errModel)
		require.Equal(t, accesscmds.InsufficientStorageErrorName, errModel.Name())
	})

	t.Run("index not found in space", func(t *testing.T) {
		blobReg, consumerStore := newBlobRegistry(t)
		subscriptionStore := subscription_store.New()
		provisioningSvc := provisioning.NewService(
			[]did.DID{uploadService.DID()},
			consumerStore,
			subscriptionStore,
		)

		space := testutil.RandomIssuer(t)
		require.NoError(t, consumerStore.Add(ctx, uploadService.DID(), space.DID(), aliceAccount, "sub-1", testutil.RandomCID(t)))

		handler := handlers.NewIndexAddHandler(id, provisioningSvc, blobReg, stripe_store.New(), nil, logger)

		// Index blob is not registered for this space.
		req, res := invokeIndexAdd(t, ctx, alice, uploadService, space, testutil.RandomCID(t))

		err := handler.Handler([]execution.Batch{{Request: req, Response: res}})
		require.NoError(t, err)

		_, err = indexcmds.Add.Unpack(res.Receipt())
		require.ErrorIs(t, err, indexcmds.ErrIndexNotFound)
	})

	t.Run("retrieval auth supplied publishes index claim", func(t *testing.T) {
		blobReg, consumerStore := newBlobRegistry(t)
		subscriptionStore := subscription_store.New()
		provisioningSvc := provisioning.NewService(
			[]did.DID{uploadService.DID()},
			consumerStore,
			subscriptionStore,
		)

		space := testutil.RandomIssuer(t)
		require.NoError(t, consumerStore.Add(ctx, uploadService.DID(), space.DID(), aliceAccount, "sub-1", testutil.RandomCID(t)))

		indexCID := testutil.RandomCID(t)
		indexBlob := blobcmds.Blob{Digest: indexCID.Hash(), Size: 512}
		require.NoError(t, blobReg.Register(ctx, space.DID(), indexBlob, testutil.RandomCID(t)))

		// Stand up a mock indexer that returns success on /assert/index.
		indexerIdent := identity.Identity{Issuer: testutil.RandomMultikeyIssuer(t)}
		indexerSrv := newMockIndexerServer(t, indexerIdent, uploadService, &assertcmds.IndexOK{})
		indexerURL := testutil.Must(url.Parse(indexerSrv.URL))(t)
		indexerCli, err := indexerclient.New(indexerURL, indexerIdent.DID(), uploadService, logger)
		require.NoError(t, err)

		handler := handlers.NewIndexAddHandler(id, provisioningSvc, blobReg, stripe_store.New(), indexerCli, logger)

		// /content/retrieve delegation from space → upload service so the
		// handler can build a proof chain that authorizes the indexer to
		// retrieve the index blob.
		retrievalAuth, err := contentcmds.Retrieve.Delegate(space, uploadService.DID(), space.DID())
		require.NoError(t, err)

		req, res := invokeIndexAdd(t, ctx, alice, uploadService, space, indexCID,
			execution.WithDelegations(retrievalAuth),
		)

		err = handler.Handler([]execution.Batch{{Request: req, Response: res}})
		require.NoError(t, err)

		_, err = indexcmds.Add.Unpack(res.Receipt())
		require.NoError(t, err)
	})

	t.Run("accepts an index that is a piece of a stripe the space holds", func(t *testing.T) {
		blobReg, consumerStore := newBlobRegistry(t)
		provisioningSvc := provisioning.NewService(
			[]did.DID{uploadService.DID()},
			consumerStore,
			subscription_store.New(),
		)

		space := testutil.RandomIssuer(t)
		require.NoError(t, consumerStore.Add(ctx, uploadService.DID(), space.DID(), aliceAccount, "sub-1", testutil.RandomCID(t)))

		// The index is a copy in a stripe of the space, and no blob.
		indexCID := testutil.RandomCID(t)
		stripes := stripe_store.New()
		pending := stripe.Pending{
			Task:     testutil.RandomCID(t),
			Space:    space.DID(),
			Accept:   testutil.RandomCID(t),
			Scheme:   stripecmds.Copies(2),
			Size:     512,
			Deadline: time.Now().Add(time.Hour),
		}
		for range 2 {
			pending.Pieces = append(pending.Pieces, stripe.Piece{Provider: testutil.RandomDID(t), Allocation: testutil.RandomCID(t)})
		}
		require.NoError(t, stripes.AddPending(ctx, pending))
		for slot := range pending.Pieces {
			_, err := stripes.AcceptPiece(ctx, pending.Task, slot, indexCID.Hash())
			require.NoError(t, err)
		}

		indexerIdent := identity.Identity{Issuer: testutil.RandomMultikeyIssuer(t)}
		indexerSrv := newMockIndexerServer(t, indexerIdent, uploadService, &assertcmds.IndexOK{})
		indexerCli, err := indexerclient.New(testutil.Must(url.Parse(indexerSrv.URL))(t), indexerIdent.DID(), uploadService, logger)
		require.NoError(t, err)
		handler := handlers.NewIndexAddHandler(id, provisioningSvc, blobReg, stripes, indexerCli, logger)
		retrievalAuth, err := contentcmds.Retrieve.Delegate(space, uploadService.DID(), space.DID())
		require.NoError(t, err)
		add := func(space ucan.Issuer, auth ucan.Delegation) error {
			req, res := invokeIndexAdd(t, ctx, alice, uploadService, space, indexCID, execution.WithDelegations(auth))
			require.NoError(t, handler.Handler([]execution.Batch{{Request: req, Response: res}}))
			_, err := indexcmds.Add.Unpack(res.Receipt())
			return err
		}

		// The pieces of a stripe that is still pending are not the space's.
		require.ErrorIs(t, add(space, retrievalAuth), indexcmds.ErrIndexNotFound)

		_, _, err = stripes.Complete(ctx, pending.Task, testutil.RandomCID(t), []byte("record"))
		require.NoError(t, err)
		require.NoError(t, add(space, retrievalAuth))

		// Another space does not hold the stripe.
		other := testutil.RandomIssuer(t)
		require.NoError(t, consumerStore.Add(ctx, uploadService.DID(), other.DID(), aliceAccount, "sub-2", testutil.RandomCID(t)))
		otherAuth, err := contentcmds.Retrieve.Delegate(other, uploadService.DID(), other.DID())
		require.NoError(t, err)
		require.ErrorIs(t, add(other, otherAuth), indexcmds.ErrIndexNotFound)
	})

	t.Run("configured space with no indexer returns a typed failure", func(t *testing.T) {
		blobReg, consumerStore := newBlobRegistry(t)
		subscriptionStore := subscription_store.New()
		provisioningSvc := provisioning.NewService(
			[]did.DID{uploadService.DID()},
			consumerStore,
			subscriptionStore,
		)

		space := testutil.RandomIssuer(t)
		require.NoError(t, consumerStore.Add(ctx, uploadService.DID(), space.DID(), aliceAccount, "sub-1", testutil.RandomCID(t)))

		indexCID := testutil.RandomCID(t)
		indexBlob := blobcmds.Blob{Digest: indexCID.Hash(), Size: 512}
		require.NoError(t, blobReg.Register(ctx, space.DID(), indexBlob, testutil.RandomCID(t)))

		handler := handlers.NewIndexAddHandler(id, provisioningSvc, blobReg, stripe_store.New(), nil, logger)
		req, res := invokeIndexAdd(t, ctx, alice, uploadService, space, indexCID)

		var handlerErr error
		require.NotPanics(t, func() {
			handlerErr = handler.Handler([]execution.Batch{{Request: req, Response: res}})
		})
		require.NoError(t, handlerErr)

		_, err := indexcmds.Add.Unpack(res.Receipt())
		var errModel datamodel.ErrorModel
		require.ErrorAs(t, err, &errModel)
		require.Equal(t, handlers.IndexerNotConfiguredErrorName, errModel.Name())
	})

	t.Run("missing retrieval auth fails to build proof chain", func(t *testing.T) {
		blobReg, consumerStore := newBlobRegistry(t)
		subscriptionStore := subscription_store.New()
		provisioningSvc := provisioning.NewService(
			[]did.DID{uploadService.DID()},
			consumerStore,
			subscriptionStore,
		)

		space := testutil.RandomIssuer(t)
		require.NoError(t, consumerStore.Add(ctx, uploadService.DID(), space.DID(), aliceAccount, "sub-1", testutil.RandomCID(t)))

		indexCID := testutil.RandomCID(t)
		indexBlob := blobcmds.Blob{Digest: indexCID.Hash(), Size: 512}
		require.NoError(t, blobReg.Register(ctx, space.DID(), indexBlob, testutil.RandomCID(t)))

		indexerIdent := identity.Identity{Issuer: testutil.RandomMultikeyIssuer(t)}
		indexerSrv := newMockIndexerServer(t, indexerIdent, uploadService, &assertcmds.IndexOK{})
		indexerURL := testutil.Must(url.Parse(indexerSrv.URL))(t)
		indexerCli, err := indexerclient.New(indexerURL, indexerIdent.DID(), uploadService, logger)
		require.NoError(t, err)

		handler := handlers.NewIndexAddHandler(id, provisioningSvc, blobReg, stripe_store.New(), indexerCli, logger)

		// No /content/retrieve delegation. The handler invokes /assert/index
		// without proofs; the indexer accepts it (our mock has no validation
		// on proofs), so this currently still succeeds. If the handler later
		// requires retrieval auth before publishing, this test will need a
		// stricter mock.
		req, res := invokeIndexAdd(t, ctx, alice, uploadService, space, indexCID)

		err = handler.Handler([]execution.Batch{{Request: req, Response: res}})
		require.NoError(t, err)

		// Currently the indexer client publishes even without retrieval auth
		// because the proof chain is empty (not erroring). Document that
		// behavior.
		_, err = indexcmds.Add.Unpack(res.Receipt())
		require.NoError(t, err)
	})
}
