package routing

import (
	"fmt"
	"math/rand"
	"testing"

	"github.com/stretchr/testify/require"
)

// nodesIn returns one node of weight 1 for each count, in domains d0, d1, ...
func nodesIn(counts ...int) []stripeNode {
	var nodes []stripeNode
	for d, count := range counts {
		for range count {
			nodes = append(nodes, stripeNode{domain: fmt.Sprintf("d%d", d), weight: 1})
		}
	}
	return nodes
}

// perDomainCounts returns how many slots each domain was given, most first.
func perDomainCounts(t *testing.T, nodes []stripeNode, placed []int) map[string]int {
	t.Helper()
	seen := map[int]bool{}
	counts := map[string]int{}
	for _, i := range placed {
		require.False(t, seen[i], "node %d has two slots", i)
		seen[i] = true
		counts[nodes[i].domain]++
	}
	return counts
}

func TestPlaceStripe(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	pick := func(weights []uint64) int {
		var total uint64
		for _, w := range weights {
			total += w
		}
		return pickWeighted(weights, uint64(rng.Int63n(int64(total))))
	}

	tests := []struct {
		name      string
		nodes     []stripeNode
		slots     int
		perDomain int
		// want is the number of slots in each domain, by domain; nil when the
		// stripe cannot be placed.
		want map[string]int
	}{
		{
			name:  "RS 8+4 puts 3 in each of four enclosures",
			nodes: nodesIn(4, 4, 4, 4), slots: 12, perDomain: 4,
			want: map[string]int{"d0": 3, "d1": 3, "d2": 3, "d3": 3},
		},
		{
			name:  "RS 8+4 puts 4 in each of three enclosures",
			nodes: nodesIn(6, 6, 6), slots: 12, perDomain: 4,
			want: map[string]int{"d0": 4, "d1": 4, "d2": 4},
		},
		{
			name:  "RS 8+4 does not fit two enclosures",
			nodes: nodesIn(12, 12), slots: 12, perDomain: 4,
		},
		{
			name:  "a small enclosure takes what it can and the rest stay even",
			nodes: nodesIn(1, 6, 6, 6), slots: 12, perDomain: 4,
			want: map[string]int{"d0": 1, "d1": 4, "d2": 4, "d3": 3},
		},
		{
			name:  "enough enclosures with too few nodes do not fit",
			nodes: nodesIn(3, 3, 3), slots: 12, perDomain: 4,
		},
		{
			name:  "three copies go to three enclosures",
			nodes: nodesIn(5, 5, 5, 5), slots: 3, perDomain: 1,
			want: map[string]int{"d0": 1, "d1": 1, "d2": 1, "d3": 0},
		},
		{
			name:  "three copies do not fit two enclosures",
			nodes: nodesIn(5, 5), slots: 3, perDomain: 1,
		},
		{
			name:  "no nodes hold nothing",
			slots: 1, perDomain: 1,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			for range 50 {
				placed, ok := placeStripe(tc.nodes, tc.slots, tc.perDomain, pick)
				if tc.want == nil {
					require.False(t, ok)
					return
				}
				require.True(t, ok)
				require.Len(t, placed, tc.slots)
				counts := perDomainCounts(t, tc.nodes, placed)
				// Which of the equal domains gets fewer is left to chance, so
				// compare how many domains hold each count.
				require.Equal(t, histogram(tc.want), histogram(counts))
				for d, n := range counts {
					require.LessOrEqual(t, n, tc.perDomain, "domain %s", d)
				}
			}
		})
	}
}

// histogram counts the domains that hold each number of slots, leaving out
// the domains that hold none.
func histogram(counts map[string]int) map[int]int {
	h := map[int]int{}
	for _, n := range counts {
		if n > 0 {
			h[n]++
		}
	}
	return h
}

// A node of weight 0 is never chosen while its domain has another, and a
// heavier node is chosen more often.
func TestPlaceStripeFollowsWeights(t *testing.T) {
	rng := rand.New(rand.NewSource(2))
	pick := func(weights []uint64) int {
		var total uint64
		for _, w := range weights {
			total += w
		}
		return pickWeighted(weights, uint64(rng.Int63n(int64(total))))
	}
	nodes := []stripeNode{
		{domain: "a", weight: 9},
		{domain: "a", weight: 1},
		{domain: "b", weight: 5},
		{domain: "b", weight: 5},
	}
	chosen := make([]int, len(nodes))
	for range 2000 {
		placed, ok := placeStripe(nodes, 2, 1, pick)
		require.True(t, ok)
		for _, i := range placed {
			chosen[i]++
		}
	}
	// One slot to each domain every time.
	require.Equal(t, 2000, chosen[0]+chosen[1])
	require.Equal(t, 2000, chosen[2]+chosen[3])
	require.InDelta(t, 1800, chosen[0], 80)
	require.InDelta(t, 1000, chosen[2], 100)
}

func TestFailureDomain(t *testing.T) {
	name := func(level uint64, path ...string) string {
		t.Helper()
		domain, ok := failureDomain(path, level)
		require.True(t, ok)
		return domain
	}

	// The same path down to the level is the same domain.
	require.Equal(t, name(2, "us-east", "site-1", "enc-0", "disk-0"), name(2, "us-east", "site-1", "enc-0", "disk-1"))
	// An enclosure's name is only unique within its site.
	require.NotEqual(t, name(2, "us-east", "site-1", "enc-0"), name(2, "us-east", "site-2", "enc-0"))
	// Entries that hold a separator do not run together.
	require.NotEqual(t, name(1, "a\x00b", "c"), name(1, "a", "b\x00c"))
	require.NotEqual(t, name(1, "a/b", "c"), name(1, "a", "b/c"))
	require.NotEqual(t, name(1, "a%2Fb", "c"), name(1, "a/b", "c"))
	// Entries are not resolved as a file path would be.
	require.NotEqual(t, name(2, "a", "..", "c"), name(2, "b", "..", "c"))
	require.Equal(t, "us-east/site-1/enc-0", name(2, "us-east", "site-1", "enc-0", "disk-0"))

	_, ok := failureDomain([]string{"us-east", "site-1"}, 2)
	require.False(t, ok)
}
