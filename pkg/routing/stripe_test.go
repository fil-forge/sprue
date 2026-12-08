package routing_test

import (
	"fmt"
	"testing"

	"github.com/fil-forge/sprue/internal/testutil"
	"github.com/fil-forge/sprue/pkg/routing"
	routingpolicy "github.com/fil-forge/sprue/pkg/store/routing_policy"
	rpmemory "github.com/fil-forge/sprue/pkg/store/routing_policy/memory"
	spmemory "github.com/fil-forge/sprue/pkg/store/storage_provider/memory"
	"github.com/fil-forge/ucantone/did"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
)

// stripeFixture is a space whose routing policy has nodes in enclosures.
type stripeFixture struct {
	svc       *routing.Service
	space     did.DID
	enclosure map[did.DID]string
	nodes     []did.DID
}

// newStripeFixture registers perEnclosure nodes of the given weight in each
// of enclosures enclosures, and points a space at a policy that spreads
// stripes across them.
func newStripeFixture(t *testing.T, enclosures, perEnclosure, weight int) stripeFixture {
	t.Helper()
	ctx := t.Context()
	providers := spmemory.New()
	policies := rpmemory.New()
	f := stripeFixture{
		svc:       routing.NewService(providers, policies, zaptest.NewLogger(t)),
		space:     testutil.RandomDID(t),
		enclosure: map[did.DID]string{},
	}
	paths := map[did.DID][]string{}
	for e := range enclosures {
		for d := range perEnclosure {
			node := addProvider(t, providers, weight, nil).Provider
			name := fmt.Sprintf("enc-%d", e)
			paths[node] = []string{"us-east", "site-1", name, fmt.Sprintf("disk-%d", d)}
			f.enclosure[node] = name
			f.nodes = append(f.nodes, node)
		}
	}
	level := uint64(2)
	policy := testutil.RandomDID(t)
	require.NoError(t, policies.SetCandidates(ctx, policy, f.nodes, testutil.RandomCID(t), routingpolicy.WithFailureDomains(paths, &level)))
	require.NoError(t, policies.SetSpacePolicy(ctx, f.space, policy, testutil.RandomCID(t)))
	return f
}

func TestSelectStripeProviders(t *testing.T) {
	ctx := t.Context()

	t.Run("spreads RS 8+4 across four enclosures", func(t *testing.T) {
		f := newStripeFixture(t, 4, 4, 100)
		selected, err := f.svc.SelectStripeProviders(ctx, f.space, 12, 4)
		require.NoError(t, err)
		require.Len(t, selected, 12)

		seen := map[did.DID]bool{}
		perEnclosure := map[string]int{}
		for _, s := range selected {
			require.False(t, seen[s.ID], "node %s has two slots", s.ID)
			seen[s.ID] = true
			perEnclosure[f.enclosure[s.ID]]++
		}
		require.Equal(t, map[string]int{"enc-0": 3, "enc-1": 3, "enc-2": 3, "enc-3": 3}, perEnclosure)
	})

	t.Run("puts each copy in its own enclosure", func(t *testing.T) {
		f := newStripeFixture(t, 3, 2, 100)
		selected, err := f.svc.SelectStripeProviders(ctx, f.space, 3, 1)
		require.NoError(t, err)
		perEnclosure := map[string]int{}
		for _, s := range selected {
			perEnclosure[f.enclosure[s.ID]]++
		}
		require.Equal(t, map[string]int{"enc-0": 1, "enc-1": 1, "enc-2": 1}, perEnclosure)
	})

	t.Run("fails for a space with no routing policy", func(t *testing.T) {
		f := newStripeFixture(t, 4, 4, 100)
		_, err := f.svc.SelectStripeProviders(ctx, testutil.RandomDID(t), 12, 4)
		require.ErrorIs(t, err, routing.ErrNoRoutingPolicy)
	})

	t.Run("fails when the policy has too few enclosures", func(t *testing.T) {
		f := newStripeFixture(t, 2, 12, 100)
		_, err := f.svc.SelectStripeProviders(ctx, f.space, 12, 4)
		require.ErrorIs(t, err, routing.ErrInsufficientFailureDomains)
	})

	t.Run("counts a candidate listed twice as one node", func(t *testing.T) {
		providers := spmemory.New()
		policies := rpmemory.New()
		svc := routing.NewService(providers, policies, zaptest.NewLogger(t))
		space, policy := testutil.RandomDID(t), testutil.RandomDID(t)
		a := addProvider(t, providers, 100, nil).Provider
		b := addProvider(t, providers, 100, nil).Provider
		paths := map[did.DID][]string{
			a: {"us-east", "site-1", "enc-0", "disk-0"},
			b: {"us-east", "site-1", "enc-1", "disk-0"},
		}
		level := uint64(2)
		require.NoError(t, policies.SetCandidates(ctx, policy, []did.DID{a, a, b, b}, testutil.RandomCID(t), routingpolicy.WithFailureDomains(paths, &level)))
		require.NoError(t, policies.SetSpacePolicy(ctx, space, policy, testutil.RandomCID(t)))

		// Two nodes cannot hold four slots, however often they are listed.
		_, err := svc.SelectStripeProviders(ctx, space, 4, 2)
		require.ErrorIs(t, err, routing.ErrInsufficientFailureDomains)
	})

	t.Run("fails when the policy sets no level", func(t *testing.T) {
		providers := spmemory.New()
		policies := rpmemory.New()
		svc := routing.NewService(providers, policies, zaptest.NewLogger(t))
		space, policy := testutil.RandomDID(t), testutil.RandomDID(t)
		node := addProvider(t, providers, 100, nil).Provider
		require.NoError(t, policies.SetCandidates(ctx, policy, []did.DID{node}, testutil.RandomCID(t)))
		require.NoError(t, policies.SetSpacePolicy(ctx, space, policy, testutil.RandomCID(t)))

		_, err := svc.SelectStripeProviders(ctx, space, 1, 1)
		require.ErrorIs(t, err, routing.ErrInsufficientFailureDomains)
	})

	t.Run("fails as unavailable when the policy fits but its nodes take no data", func(t *testing.T) {
		f := newStripeFixture(t, 4, 4, 0)
		_, err := f.svc.SelectStripeProviders(ctx, f.space, 12, 4)
		require.ErrorIs(t, err, routing.ErrCandidateUnavailable)
	})

	t.Run("leaves out excluded nodes", func(t *testing.T) {
		f := newStripeFixture(t, 3, 2, 100)
		excluded := f.nodes[0]
		for range 20 {
			selected, err := f.svc.SelectStripeProviders(ctx, f.space, 3, 1, routing.WithExclusions(excluded))
			require.NoError(t, err)
			for _, s := range selected {
				require.NotEqual(t, excluded, s.ID)
			}
		}

		// With a whole enclosure excluded the copies no longer fit.
		_, err := f.svc.SelectStripeProviders(ctx, f.space, 3, 1, routing.WithExclusions(f.nodes[0], f.nodes[1]))
		require.ErrorIs(t, err, routing.ErrCandidateUnavailable)
	})

	t.Run("chooses only the slots that placed nodes do not hold", func(t *testing.T) {
		// Five nodes to an enclosure leave two spare in each, so both lost
		// slots can be replaced where they were.
		f := newStripeFixture(t, 4, 5, 100)
		first, err := f.svc.SelectStripeProviders(ctx, f.space, 12, 4)
		require.NoError(t, err)

		// The nodes of slots 0 and 5 failed: they are excluded, and the rest
		// keep their slots.
		var kept []did.DID
		for slot, s := range first {
			if slot != 0 && slot != 5 {
				kept = append(kept, s.ID)
			}
		}
		for range 20 {
			replaced, err := f.svc.SelectStripeProviders(ctx, f.space, 12, 4,
				routing.WithPlaced(kept...), routing.WithExclusions(first[0].ID, first[5].ID))
			require.NoError(t, err)
			require.Len(t, replaced, 2)

			seen := map[did.DID]bool{first[0].ID: true, first[5].ID: true}
			perEnclosure := map[string]int{}
			for _, id := range kept {
				seen[id] = true
				perEnclosure[f.enclosure[id]]++
			}
			for _, s := range replaced {
				require.False(t, seen[s.ID], "node %s was placed or excluded", s.ID)
				seen[s.ID] = true
				perEnclosure[f.enclosure[s.ID]]++
			}
			require.Equal(t, map[string]int{"enc-0": 3, "enc-1": 3, "enc-2": 3, "enc-3": 3}, perEnclosure)
		}
	})

	t.Run("fails when a node is placed twice", func(t *testing.T) {
		f := newStripeFixture(t, 3, 2, 100)
		_, err := f.svc.SelectStripeProviders(ctx, f.space, 3, 3, routing.WithPlaced(f.nodes[0], f.nodes[0]))
		require.ErrorContains(t, err, "placed twice")
	})

	t.Run("fails as unavailable when no node is left for a lost slot", func(t *testing.T) {
		f := newStripeFixture(t, 3, 1, 100)
		first, err := f.svc.SelectStripeProviders(ctx, f.space, 3, 1)
		require.NoError(t, err)
		_, err = f.svc.SelectStripeProviders(ctx, f.space, 3, 1,
			routing.WithPlaced(first[1].ID, first[2].ID), routing.WithExclusions(first[0].ID))
		require.ErrorIs(t, err, routing.ErrCandidateUnavailable)
	})
}
