package memory

import (
	"github.com/fil-forge/sprue/pkg/store/agent"
	memagent "github.com/fil-forge/sprue/pkg/store/agent/memory"
	blobregistry "github.com/fil-forge/sprue/pkg/store/blob_registry"
	memblobregistry "github.com/fil-forge/sprue/pkg/store/blob_registry/memory"
	"github.com/fil-forge/sprue/pkg/store/consumer"
	memconsumer "github.com/fil-forge/sprue/pkg/store/consumer/memory"
	"github.com/fil-forge/sprue/pkg/store/customer"
	memcustomer "github.com/fil-forge/sprue/pkg/store/customer/memory"
	"github.com/fil-forge/sprue/pkg/store/delegation"
	memdelegation "github.com/fil-forge/sprue/pkg/store/delegation/memory"
	"github.com/fil-forge/sprue/pkg/store/metrics"
	memmetrics "github.com/fil-forge/sprue/pkg/store/metrics/memory"
	"github.com/fil-forge/sprue/pkg/store/replica"
	memreplica "github.com/fil-forge/sprue/pkg/store/replica/memory"
	"github.com/fil-forge/sprue/pkg/store/revocation"
	memrevocation "github.com/fil-forge/sprue/pkg/store/revocation/memory"
	routingpolicy "github.com/fil-forge/sprue/pkg/store/routing_policy"
	memroutingpolicy "github.com/fil-forge/sprue/pkg/store/routing_policy/memory"
	spacediff "github.com/fil-forge/sprue/pkg/store/space_diff"
	memspacediff "github.com/fil-forge/sprue/pkg/store/space_diff/memory"
	storageprovider "github.com/fil-forge/sprue/pkg/store/storage_provider"
	memstorageprovider "github.com/fil-forge/sprue/pkg/store/storage_provider/memory"
	"github.com/fil-forge/sprue/pkg/store/stripe"
	memstripe "github.com/fil-forge/sprue/pkg/store/stripe/memory"
	"github.com/fil-forge/sprue/pkg/store/subscription"
	memsubscription "github.com/fil-forge/sprue/pkg/store/subscription/memory"
	"github.com/fil-forge/sprue/pkg/store/upload"
	memupload "github.com/fil-forge/sprue/pkg/store/upload/memory"
	uploaddiff "github.com/fil-forge/sprue/pkg/store/upload_diff"
	memuploaddiff "github.com/fil-forge/sprue/pkg/store/upload_diff/memory"
	"github.com/fil-forge/sprue/pkg/stripetask"
	"go.uber.org/fx"
)

var Module = fx.Module("memory-store",
	fx.Provide(
		NewAgentStore,
		NewBlobRegistry,
		NewConsumerStore,
		NewCustomerStore,
		NewDelegationStore,
		NewSpaceMetricsStore,
		NewAdminMetricsStore,
		NewReplicaStore,
		NewRevocationStore,
		NewRoutingPolicyStore,
		NewSpaceDiffStore,
		NewUploadDiffStore,
		NewStorageProviderStore,
		NewStripeStore,
		NewStripePutRecorder,
		NewStripeAllocator,
		NewStripeRemover,
		NewSubscriptionStore,
		NewUploadStore,
	),
)

func NewAgentStore() agent.Store {
	return memagent.New()
}

func NewBlobRegistry(spaceDiffStore spacediff.Store, spaceMetrics metrics.SpaceStore, adminMetrics metrics.Store) blobregistry.Store {
	return memblobregistry.New(spaceDiffStore, spaceMetrics, adminMetrics)
}

func NewConsumerStore() consumer.Store {
	return memconsumer.New()
}

func NewCustomerStore() customer.Store {
	return memcustomer.New()
}

func NewDelegationStore() delegation.Store {
	return memdelegation.New()
}

func NewSpaceMetricsStore() metrics.SpaceStore {
	return memmetrics.NewSpaceStore()
}

func NewAdminMetricsStore() metrics.Store {
	return memmetrics.New()
}

func NewStripeStore() stripe.Store {
	return memstripe.New()
}

// NewStripePutRecorder stands in for the stripe tasks, which need the task
// queues of the Postgres backend: it fails every put of a stripe piece.
func NewStripePutRecorder() stripetask.PutRecorder {
	return stripetask.Unavailable{}
}

// NewStripeAllocator stands in for the stripe tasks too: it fails every
// /stripe/add, since a stripe cannot be stored without them.
func NewStripeAllocator() stripetask.Allocator {
	return stripetask.Unavailable{}
}

// NewStripeRemover removes nothing: this backend holds no stripes.
func NewStripeRemover() stripetask.Remover {
	return stripetask.Unavailable{}
}

func NewReplicaStore() replica.Store {
	return memreplica.New()
}

func NewRevocationStore() revocation.Store {
	return memrevocation.New()
}

func NewRoutingPolicyStore() routingpolicy.Store {
	return memroutingpolicy.New()
}

func NewSpaceDiffStore() spacediff.Store {
	return memspacediff.New()
}

func NewUploadDiffStore() uploaddiff.Store {
	return memuploaddiff.New()
}

func NewStorageProviderStore() storageprovider.Store {
	return memstorageprovider.New()
}

func NewSubscriptionStore() subscription.Store {
	return memsubscription.New()
}

func NewUploadStore(uploadDiffStore uploaddiff.Store, spaceMetrics metrics.SpaceStore, adminMetrics metrics.Store) upload.Store {
	return memupload.New(uploadDiffStore, spaceMetrics, adminMetrics)
}
