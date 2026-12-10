package handlers

import (
	"fmt"

	"go.uber.org/zap"

	accesscmds "github.com/fil-forge/libforge/commands/access"
	indexcmds "github.com/fil-forge/libforge/commands/index"
	"github.com/fil-forge/libforge/identity"
	ucanlib "github.com/fil-forge/libforge/ucan"
	"github.com/fil-forge/sprue/pkg/indexerclient"
	"github.com/fil-forge/sprue/pkg/provisioning"
	blobregistry "github.com/fil-forge/sprue/pkg/store/blob_registry"
	"github.com/fil-forge/sprue/pkg/store/stripe"
	"github.com/fil-forge/ucantone/binding"
	"github.com/fil-forge/ucantone/errors"
	"github.com/fil-forge/ucantone/server"
)

const IndexerNotConfiguredErrorName = "IndexerNotConfigured"

var ErrIndexerNotConfigured = errors.New(IndexerNotConfiguredErrorName, "indexer is not configured")

func NewIndexAddHandler(id identity.Identity, provisioningSvc *provisioning.Service, blobRegistry blobregistry.Store, stripeStore stripe.Store, indexerClient *indexerclient.Client, logger *zap.Logger) server.Route {
	log := logger.With(zap.Stringer("handler", indexcmds.Add))
	return indexcmds.Add.Route(
		func(req *binding.Request[*indexcmds.AddArguments], res *binding.Response[*indexcmds.AddOK]) error {
			args := req.Task().Arguments()
			space := req.Invocation().Subject()
			index := args.Index

			log := log.With(
				zap.Stringer("space", space),
				zap.Stringer("index", index),
			)
			log.Debug("adding index")

			provs, err := provisioningSvc.ListServiceProviders(req.Context(), space)
			if err != nil {
				log.Error("failed to list service providers", zap.Error(err))
				return fmt.Errorf("listing service providers: %w", err)
			}
			if len(provs) == 0 {
				log.Warn("space has no service provider")
				return res.SetFailure(errors.New(accesscmds.InsufficientStorageErrorName, "space has no service provider"))
			}

			// Ensure the index is stored in the agent's space: as a blob
			// listed there, or as a piece of a stripe the space holds.
			_, err = blobRegistry.Get(req.Context(), space, index.Hash())
			if errors.Is(err, blobregistry.ErrEntryNotFound) {
				piece, err := stripeStore.HasPiece(req.Context(), space, index.Hash())
				if err != nil {
					log.Error("failed to look for the index among stripe pieces", zap.Error(err))
					return fmt.Errorf("looking for the index among stripe pieces: %w", err)
				}
				if !piece {
					log.Warn("index not found in space")
					return res.SetFailure(indexcmds.ErrIndexNotFound)
				}
			} else if err != nil {
				log.Error("failed to get index from blob registry", zap.Error(err))
				return err
			}

			if indexerClient == nil {
				log.Warn("indexer is not configured")
				return res.SetFailure(ErrIndexerNotConfigured)
			}

			// Request MUST include a delegation to the upload service that gives it
			// the ability to retrieve the index (a /content/retrieve delegation).
			// This is re-delegated to the indexer for indexing.
			proofStore := ucanlib.NewContainerProofStore(req.Metadata())
			// Publish to indexer with retrieval authorization
			if _, err := indexerClient.PublishIndexClaim(req.Context(), space, index, proofStore); err != nil {
				log.Error("failed to publish index claim", zap.Error(err))
				return fmt.Errorf("publishing index claim: %w", err)
			}

			return res.SetSuccess(&indexcmds.AddOK{})
		},
	)
}
