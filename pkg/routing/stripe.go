package routing

import (
	"context"
	stderrors "errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	stripecmds "github.com/fil-forge/libforge/commands/stripe"
	routingpolicy "github.com/fil-forge/sprue/pkg/store/routing_policy"
	storageprovider "github.com/fil-forge/sprue/pkg/store/storage_provider"
	"github.com/fil-forge/ucantone/did"
	"github.com/fil-forge/ucantone/errors"
	"go.uber.org/zap"
)

const (
	NoRoutingPolicyErrorName            = stripecmds.NoRoutingPolicyErrorName
	InsufficientFailureDomainsErrorName = stripecmds.InsufficientFailureDomainsErrorName
)

var (
	// ErrNoRoutingPolicy is returned when a stripe is placed for a space that
	// has no routing policy.
	ErrNoRoutingPolicy = errors.New(NoRoutingPolicyErrorName, "space has no routing policy")
	// ErrInsufficientFailureDomains is returned when a space's routing policy
	// cannot hold a stripe by the placement rule, whichever of its nodes are
	// available.
	ErrInsufficientFailureDomains = errors.New(InsufficientFailureDomainsErrorName, "routing policy has too few failure domains for the stripe")
)

// SelectStripeProviders chooses a storage node for each of a stripe's slots
// from the candidates of the space's routing policy, and returns them in slot
// order. No node gets two slots, no failure domain at the policy's level gets
// more than perDomain, and the slots are spread across the domains as evenly
// as the domains allow. perDomain is m for a Reed-Solomon stripe and 1 for
// copies.
//
// With [WithPlaced], the nodes named keep the slots they hold, and only the
// remaining slots are chosen and returned, by the same rule.
//
// It returns [ErrNoRoutingPolicy] if the space has no routing policy, and
// [ErrInsufficientFailureDomains] if the policy sets no level or its
// candidates cannot hold the stripe. When the policy could hold the stripe
// but too few of its nodes are taking data, it returns
// [ErrCandidateUnavailable].
func (s *Service) SelectStripeProviders(ctx context.Context, space did.DID, slots int, perDomain int, options ...SelectOption) ([]StorageProviderInfo, error) {
	cfg := &selectCfg{}
	for _, option := range options {
		option(cfg)
	}
	log := s.logger.With(zap.Stringer("space", space), zap.Int("slots", slots), zap.Int("perDomain", perDomain))
	if slots < 1 || perDomain < 1 || len(cfg.placed) > slots {
		return nil, fmt.Errorf("placing a stripe of %d slots with %d to a domain and %d placed", slots, perDomain, len(cfg.placed))
	}
	for i, p := range cfg.placed {
		if slices.Contains(cfg.placed[:i], p) {
			return nil, fmt.Errorf("placing a stripe with node %s placed twice", p)
		}
	}

	ref, err := s.policyStore.GetSpacePolicy(ctx, space)
	if err != nil {
		if stderrors.Is(err, routingpolicy.ErrSpacePolicyNotFound) {
			return nil, ErrNoRoutingPolicy
		}
		return nil, fmt.Errorf("getting space routing policy: %w", err)
	}
	policy, err := s.policyStore.GetPolicy(ctx, ref.Policy)
	if err != nil {
		if stderrors.Is(err, routingpolicy.ErrPolicyNotFound) {
			log.Error("space references unknown routing policy", zap.Stringer("policy", ref.Policy))
			return nil, ErrNoRoutingPolicy
		}
		return nil, fmt.Errorf("getting routing policy: %w", err)
	}
	log = log.With(zap.Stringer("policy", policy.Policy))
	if policy.Level == nil {
		log.Warn("routing policy sets no level, so it stores no stripes")
		return nil, ErrInsufficientFailureDomains
	}

	// Whether the policy can hold the stripe at all is a question of its
	// candidates, whichever of them are taking data now. A candidate listed
	// twice is still one node.
	all := make([]stripeNode, 0, len(policy.Candidates))
	listed := make(map[did.DID]struct{}, len(policy.Candidates))
	for _, c := range policy.Candidates {
		if _, ok := listed[c]; ok {
			continue
		}
		listed[c] = struct{}{}
		domain, ok := failureDomain(policy.Paths[c], *policy.Level)
		if !ok {
			log.Error("routing policy candidate has no failure domain at the policy's level", zap.Stringer("candidate", c))
			continue
		}
		all = append(all, stripeNode{domain: domain, weight: 1})
	}
	if _, ok := placeStripe(all, nil, slots, perDomain, firstOf); !ok {
		log.Warn("routing policy cannot hold the stripe", zap.Int("candidates", len(all)))
		return nil, ErrInsufficientFailureDomains
	}

	providers, err := listProviders(ctx, s.storageProviderStore)
	if err != nil {
		log.Error("failed to list storage providers", zap.Error(err))
		return nil, err
	}
	providers = filterToCandidates(providers, policy.Candidates)
	providers = filterExcludedProviders(providers, cfg.exclusions)
	providers = filterExcludedProviders(providers, cfg.placed)
	providers = filterZeroWeightProviders(providers)

	held := make([]string, 0, len(cfg.placed))
	for _, p := range cfg.placed {
		domain, ok := failureDomain(policy.Paths[p], *policy.Level)
		if !ok {
			return nil, fmt.Errorf("placed node %s has no failure domain in the routing policy", p)
		}
		held = append(held, domain)
	}

	var available []storageprovider.Record
	var nodes []stripeNode
	for _, p := range providers {
		domain, ok := failureDomain(policy.Paths[p.Provider], *policy.Level)
		if !ok {
			continue
		}
		available = append(available, p)
		nodes = append(nodes, stripeNode{domain: domain, weight: uint64(p.Weight)})
	}
	placed, ok := placeStripe(nodes, held, slots, perDomain, weightedRandomInt)
	if !ok {
		log.Warn("too few of the routing policy's candidates are available to hold the stripe", zap.Int("available", len(nodes)))
		return nil, ErrCandidateUnavailable
	}

	selected := make([]StorageProviderInfo, 0, len(placed))
	for _, i := range placed {
		selected = append(selected, StorageProviderInfo{
			ID:       available[i].Provider,
			Endpoint: available[i].Endpoint,
			Proofs:   available[i].Proofs,
		})
	}
	return selected, nil
}

// failureDomain names the failure domain of a path at a level: the path down
// to that level, since an enclosure's name is only unique within its site. It
// reports false when the path does not reach the level.
//
// The name is the entries escaped and joined as a path, such as
// "us-east/site-1/enc-0". Escaping keeps an entry that holds a "/" from
// running into the next, so two different paths never give the same name.
func failureDomain(path []string, level uint64) (string, bool) {
	if uint64(len(path)) <= level {
		return "", false
	}
	entries := make([]string, 0, level+1)
	for _, entry := range path[:level+1] {
		entries = append(entries, url.PathEscape(entry))
	}
	return strings.Join(entries, "/"), true
}

// stripeNode is a storage node that can take one slot of a stripe.
type stripeNode struct {
	domain string
	weight uint64
}

// placeStripe chooses a node for each of a stripe's slots and returns their
// indexes in nodes, in slot order. It reports false when the nodes cannot
// hold the stripe with no more than perDomain slots to a domain.
//
// held names the domain of each slot that already has a node, one entry for
// each. Those slots count against their domains, and nodes are chosen for the
// rest only.
//
// Each slot goes to a domain that has the fewest slots so far among those
// with room and a node to spare, so the slots end up as even across the
// domains as the domains allow. pick chooses among weights: it picks among
// such domains by the total weight of their spare nodes, then among the
// domain's spare nodes by weight.
func placeStripe(nodes []stripeNode, held []string, slots int, perDomain int, pick func(weights []uint64) int) ([]int, bool) {
	type domain struct {
		spare  []int // indexes in nodes not yet given a slot
		placed int
	}
	var order []string
	domains := map[string]*domain{}
	get := func(name string) *domain {
		d, ok := domains[name]
		if !ok {
			d = &domain{}
			domains[name] = d
			order = append(order, name)
		}
		return d
	}
	for i, n := range nodes {
		d := get(n.domain)
		d.spare = append(d.spare, i)
	}
	for _, name := range held {
		d := get(name)
		d.placed++
		// The slots held already break the rule, and no choice for the rest
		// mends it.
		if d.placed > perDomain {
			return nil, false
		}
	}

	slots -= len(held)
	placed := make([]int, 0, max(slots, 0))
	for len(placed) < slots {
		// The domains with room, a spare node, and the fewest slots so far.
		var open []*domain
		for _, name := range order {
			d := domains[name]
			if d.placed >= perDomain || len(d.spare) == 0 {
				continue
			}
			switch {
			case len(open) == 0 || d.placed < open[0].placed:
				open = []*domain{d}
			case d.placed == open[0].placed:
				open = append(open, d)
			}
		}
		if len(open) == 0 {
			return nil, false
		}

		weights := make([]uint64, len(open))
		for i, d := range open {
			for _, n := range d.spare {
				weights[i] += nodes[n].weight
			}
		}
		d := open[pick(weights)]

		weights = make([]uint64, len(d.spare))
		for i, n := range d.spare {
			weights[i] = nodes[n].weight
		}
		i := pick(weights)
		placed = append(placed, d.spare[i])
		d.spare = append(d.spare[:i], d.spare[i+1:]...)
		d.placed++
	}
	return placed, true
}

// firstOf always picks the first of the weights.
func firstOf([]uint64) int { return 0 }
