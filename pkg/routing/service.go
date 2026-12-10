package routing

import (
	"context"
	stderrors "errors"
	"fmt"
	"math/rand"
	"net/url"
	"slices"

	"github.com/fil-forge/libforge/commands/blob"
	routingcmds "github.com/fil-forge/libforge/commands/routing"
	"github.com/fil-forge/libforge/digestutil"
	"github.com/fil-forge/sprue/pkg/store"
	routingpolicy "github.com/fil-forge/sprue/pkg/store/routing_policy"
	storageprovider "github.com/fil-forge/sprue/pkg/store/storage_provider"
	"github.com/fil-forge/ucantone/did"
	"github.com/fil-forge/ucantone/errors"
	"github.com/fil-forge/ucantone/ucan"
	"github.com/ipfs/go-cid"
	"go.uber.org/zap"
)

const (
	CandidateUnavailableErrorName = "CandidateUnavailable"
	InvalidCandidatesErrorName    = routingcmds.InvalidCandidatesErrorName
	InvalidPathErrorName          = routingcmds.InvalidPathErrorName
)

// ErrCandidateUnavailable is returned when there are no candidates willing to
// allocate space for the given blob.
var ErrCandidateUnavailable = errors.New(CandidateUnavailableErrorName, "no storage providers available")

type selectCfg struct {
	exclusions []did.DID
	placed     []did.DID
}

type SelectOption func(*selectCfg)

// WithExclusions configures a list of storage providers that should be excluded
// from the routing selection.
func WithExclusions(providers ...did.DID) SelectOption {
	return func(cfg *selectCfg) {
		cfg.exclusions = append(cfg.exclusions, providers...)
	}
}

// WithPlaced tells [Service.SelectStripeProviders] which storage providers
// already hold slots of the stripe. They keep their slots, count against
// their failure domains, and are not chosen again.
func WithPlaced(providers ...did.DID) SelectOption {
	return func(cfg *selectCfg) {
		cfg.placed = append(cfg.placed, providers...)
	}
}

type putCfg struct {
	paths map[did.DID][]string
	level *uint64
}

type PutOption func(*putCfg)

// WithFailureDomains gives a routing policy the failure domain path of each
// candidate that has one (region, site, enclosure, disk), and the index into
// the paths that stripes are spread across, nil for a policy that stores no
// stripes.
func WithFailureDomains(paths map[did.DID][]string, level *uint64) PutOption {
	return func(cfg *putCfg) {
		cfg.paths = paths
		cfg.level = level
	}
}

type StorageProviderInfo struct {
	ID       did.DID
	Endpoint url.URL
	// Proofs are the UCAN delegations the provider granted the upload service at
	// registration (`/blob/allocate`, `/blob/accept`, `/blob/replica/allocate`),
	// used to build the proof chain for invocations sent to the provider.
	Proofs ucan.Container
}

type Service struct {
	storageProviderStore storageprovider.Store
	policyStore          routingpolicy.Store
	logger               *zap.Logger
}

func NewService(storageProviderStore storageprovider.Store, policyStore routingpolicy.Store, logger *zap.Logger) *Service {
	return &Service{
		storageProviderStore: storageProviderStore,
		policyStore:          policyStore,
		logger:               logger,
	}
}

// PutPolicy replaces the candidate set of a routing policy, creating the
// policy if it does not exist. Every candidate must be a registered storage
// provider. Violations are returned as a named error with
// [InvalidCandidatesErrorName]. Cause is the CID of the task for the invocation
// making the change.
//
// With [WithFailureDomains] the policy also stores each candidate's failure
// domain path and the level stripes are spread across. When a level is set,
// every candidate needs a path with an entry at that index; otherwise the
// error is named [InvalidPathErrorName], as it is for a path with an empty
// entry. Without the option the policy has no
// paths and no level.
func (s *Service) PutPolicy(ctx context.Context, policy did.DID, candidates []did.DID, cause cid.Cid, options ...PutOption) error {
	cfg := putCfg{}
	for _, o := range options {
		o(&cfg)
	}
	if len(candidates) == 0 {
		return errors.New(InvalidCandidatesErrorName, "routing policy requires at least one candidate")
	}
	for c, path := range cfg.paths {
		if slices.Contains(path, "") {
			return errors.New(InvalidPathErrorName, fmt.Sprintf("candidate %s has a path with an empty entry", c))
		}
	}
	if cfg.level != nil {
		for _, c := range candidates {
			if path := cfg.paths[c]; uint64(len(path)) <= *cfg.level {
				return errors.New(InvalidPathErrorName, fmt.Sprintf("candidate %s has a path of %d entries, which does not reach level %d", c, len(path), *cfg.level))
			}
		}
	}
	for _, c := range candidates {
		_, err := s.storageProviderStore.Get(ctx, c)
		if err != nil {
			if stderrors.Is(err, storageprovider.ErrStorageProviderNotFound) {
				return errors.New(InvalidCandidatesErrorName, fmt.Sprintf("candidate %s is not a registered storage provider", c))
			}
			return fmt.Errorf("getting storage provider %s: %w", c, err)
		}
	}
	if err := s.policyStore.SetCandidates(ctx, policy, candidates, cause, routingpolicy.WithFailureDomains(cfg.paths, cfg.level)); err != nil {
		return fmt.Errorf("storing routing policy: %w", err)
	}
	return nil
}

// UseSpacePolicy sets the routing policy a space references. Cause is the CID
// of the task for the invocation making the change. It may return
// [routingpolicy.ErrPolicyNotFound] if the policy has no stored candidate set.
func (s *Service) UseSpacePolicy(ctx context.Context, space did.DID, policy did.DID, cause cid.Cid) error {
	return s.policyStore.SetSpacePolicy(ctx, space, policy, cause)
}

// ClearSpacePolicy removes the routing policy reference of a space, returning
// it to default routing. It succeeds if the space has no reference.
func (s *Service) ClearSpacePolicy(ctx context.Context, space did.DID) error {
	return s.policyStore.ClearSpacePolicy(ctx, space)
}

// GetProviderInfo returns information about a registered storage provider. It
// may return [storageprovider.ErrStorageProviderNotFound].
func (s *Service) GetProviderInfo(ctx context.Context, provider did.DID) (StorageProviderInfo, error) {
	rec, err := s.storageProviderStore.Get(ctx, provider)
	if err != nil {
		return StorageProviderInfo{}, err
	}
	return StorageProviderInfo{
		ID:       rec.Provider,
		Endpoint: rec.Endpoint,
		Proofs:   rec.Proofs,
	}, nil
}

// SelectStorageProvider selects a candidate for blob allocation to the space
// from the current list of available storage nodes. When the space references
// a routing policy, only the policy's candidates are considered. It may return
// [ErrCandidateUnavailable] if no candidates are available.
func (s *Service) SelectStorageProvider(ctx context.Context, space did.DID, blob blob.BlobSpec, options ...SelectOption) (StorageProviderInfo, error) {
	cfg := &selectCfg{}
	for _, option := range options {
		option(cfg)
	}
	log := s.logger.With(zap.Stringer("space", space), zap.Uint64("size", blob.Size()))
	if digest, ok := blob.Digest(); ok {
		log = log.With(zap.String("digest", digestutil.Format(digest)))
	}
	log.Debug("selecting storage provider")

	candidates, err := listProviders(ctx, s.storageProviderStore)
	if err != nil {
		log.Error("failed to list storage providers", zap.Error(err))
		return StorageProviderInfo{}, err
	}

	total := len(candidates)

	policy, err := s.resolvePolicy(ctx, space)
	if err != nil {
		log.Error("failed to resolve routing policy", zap.Error(err))
		return StorageProviderInfo{}, err
	}
	if policy != nil {
		log = log.With(zap.Stringer("policy", policy.Policy))
		candidates = filterToCandidates(candidates, policy.Candidates)
	}

	candidates = filterExcludedProviders(candidates, cfg.exclusions)
	candidates = filterZeroWeightProviders(candidates)
	if len(candidates) == 0 {
		log.Warn("no candidates available after filters applied", zap.Int("total", total))
		return StorageProviderInfo{}, ErrCandidateUnavailable
	}

	var weights []uint64
	for _, c := range candidates {
		weights = append(weights, uint64(c.Weight))
	}
	selected := candidates[weightedRandomInt(weights)]
	return StorageProviderInfo{
		ID:       selected.Provider,
		Endpoint: selected.Endpoint,
		Proofs:   selected.Proofs,
	}, nil
}

// SelectReplicationProvider selects a candidate for blob allocation from the
// current list of available storage nodes, excluding the primary node. It may
// return [ErrCandidateUnavailable] if no candidates are available.
func (s *Service) SelectReplicationProvider(ctx context.Context, primary did.DID, blob blob.Blob, options ...SelectOption) (StorageProviderInfo, error) {
	cfg := &selectCfg{}
	for _, option := range options {
		option(cfg)
	}

	candidates, err := listProviders(ctx, s.storageProviderStore)
	if err != nil {
		return StorageProviderInfo{}, err
	}
	candidates = filterExcludedProviders(candidates, append(slices.Clone(cfg.exclusions), primary))
	candidates = filterZeroReplicationWeightProviders(candidates)
	if len(candidates) == 0 {
		return StorageProviderInfo{}, ErrCandidateUnavailable
	}

	var weights []uint64
	for _, c := range candidates {
		weights = append(weights, uint64(getReplicationWeight(c)))
	}
	selected := candidates[weightedRandomInt(weights)]
	return StorageProviderInfo{
		ID:       selected.Provider,
		Endpoint: selected.Endpoint,
		Proofs:   selected.Proofs,
	}, nil
}

// resolvePolicy returns the routing policy the space references, or nil when
// the space has none. A reference to a policy with no stored candidate set
// yields [ErrCandidateUnavailable]: the space is constrained, but to nothing.
func (s *Service) resolvePolicy(ctx context.Context, space did.DID) (*routingpolicy.PolicyRecord, error) {
	ref, err := s.policyStore.GetSpacePolicy(ctx, space)
	if err != nil {
		if stderrors.Is(err, routingpolicy.ErrSpacePolicyNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("getting space routing policy: %w", err)
	}
	rec, err := s.policyStore.GetPolicy(ctx, ref.Policy)
	if err != nil {
		if stderrors.Is(err, routingpolicy.ErrPolicyNotFound) {
			s.logger.Error("space references unknown routing policy", zap.Stringer("space", space), zap.Stringer("policy", ref.Policy))
			return nil, ErrCandidateUnavailable
		}
		return nil, fmt.Errorf("getting routing policy: %w", err)
	}
	return &rec, nil
}

func filterToCandidates(providers []storageprovider.Record, candidates []did.DID) []storageprovider.Record {
	candidateSet := make(map[did.DID]struct{}, len(candidates))
	for _, c := range candidates {
		candidateSet[c] = struct{}{}
	}

	filtered := make([]storageprovider.Record, 0, len(providers))
	for _, prov := range providers {
		if _, ok := candidateSet[prov.Provider]; ok {
			filtered = append(filtered, prov)
		}
	}
	return filtered
}

func listProviders(ctx context.Context, providerStore storageprovider.Store) ([]storageprovider.Record, error) {
	return store.Collect(ctx, func(ctx context.Context, options store.PaginationConfig) (store.Page[storageprovider.Record], error) {
		opts := []storageprovider.ListOption{}
		if options.Cursor != nil {
			opts = append(opts, storageprovider.WithListCursor(*options.Cursor))
		}
		if options.Limit != nil {
			opts = append(opts, storageprovider.WithListLimit(*options.Limit))
		}
		return providerStore.List(ctx, opts...)
	})
}

func filterExcludedProviders(providers []storageprovider.Record, exclusions []did.DID) []storageprovider.Record {
	var filtered []storageprovider.Record
	for _, prov := range providers {
		excluded := false
		for _, ex := range exclusions {
			if prov.Provider == ex {
				excluded = true
				break
			}
		}
		if !excluded {
			filtered = append(filtered, prov)
		}
	}
	return filtered
}

func filterZeroWeightProviders(providers []storageprovider.Record) []storageprovider.Record {
	var filtered []storageprovider.Record
	for _, prov := range providers {
		if prov.Weight > 0 {
			filtered = append(filtered, prov)
		}
	}
	return filtered
}

func filterZeroReplicationWeightProviders(providers []storageprovider.Record) []storageprovider.Record {
	var filtered []storageprovider.Record
	for _, prov := range providers {
		if getReplicationWeight(prov) > 0 {
			filtered = append(filtered, prov)
		}
	}
	return filtered
}

// getReplicationWeight returns the provider's replication weight, falling back
// to its weight when no replication weight is set.
func getReplicationWeight(prov storageprovider.Record) int {
	if prov.ReplicationWeight != nil {
		return *prov.ReplicationWeight
	}
	return prov.Weight
}

func weightedRandomInt(weights []uint64) int {
	totalWeight := uint64(0)
	for _, weight := range weights {
		totalWeight += weight
	}
	return pickWeighted(weights, uint64(rand.Int63n(int64(totalWeight))))
}

// pickWeighted returns the index whose cumulative weight range holds draw,
// a value in [0, sum(weights)). Index i owns exactly weights[i] draws.
func pickWeighted(weights []uint64, draw uint64) int {
	random := int64(draw)
	for i, weight := range weights {
		random -= int64(weight)
		if random < 0 {
			return i
		}
	}
	panic("did not find a weight - should never reach here")
}
