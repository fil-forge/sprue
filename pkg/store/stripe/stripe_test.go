package stripe_test

import (
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	stripecmds "github.com/fil-forge/libforge/commands/stripe"
	"github.com/fil-forge/sprue/internal/testutil"
	"github.com/fil-forge/sprue/pkg/store/stripe"
	stripememory "github.com/fil-forge/sprue/pkg/store/stripe/memory"
	stripepostgres "github.com/fil-forge/sprue/pkg/store/stripe/postgres"
	"github.com/multiformats/go-multihash"
	"github.com/stretchr/testify/require"
)

type StoreKind string

const (
	Memory   StoreKind = "memory"
	Postgres StoreKind = "postgres"
)

var storeKinds = []StoreKind{Memory, Postgres}

func makeStore(t *testing.T, k StoreKind) stripe.Store {
	switch k {
	case Memory:
		return stripememory.New()
	case Postgres:
		if testutil.IsRunningInCI(t) && runtime.GOOS == "linux" {
			if !testutil.IsDockerAvailable(t) {
				t.Fatalf("docker is expected in CI linux testing environments, but wasn't found")
			}
		}
		if !testutil.IsDockerAvailable(t) {
			t.SkipNow()
		}
		return stripepostgres.New(testutil.CreatePostgres(t))
	}
	panic("unknown store kind")
}

// newPending returns a pending stripe of the given number of slots, none of
// them accepted.
func newPending(t *testing.T, slots int) stripe.Pending {
	t.Helper()
	pending := stripe.Pending{
		Task:     testutil.RandomCID(t),
		Space:    testutil.RandomDID(t),
		Accept:   testutil.RandomCID(t),
		Scheme:   stripecmds.ReedSolomon(uint64(slots-1), 1, 1024),
		Size:     4096,
		Deadline: time.Now().Add(time.Hour).UTC().Truncate(time.Millisecond),
	}
	for range slots {
		pending.Pieces = append(pending.Pieces, stripe.Piece{Provider: testutil.RandomDID(t), Allocation: testutil.RandomCID(t)})
	}
	return pending
}

// acceptAll accepts every slot of a pending stripe with a random digest, and
// returns the digests in slot order.
func acceptAll(t *testing.T, s stripe.Store, pending stripe.Pending) []multihash.Multihash {
	t.Helper()
	var digests []multihash.Multihash
	for slot := range pending.Pieces {
		digest := testutil.RandomMultihash(t)
		_, err := s.AcceptPiece(t.Context(), pending.Task, slot, digest)
		require.NoError(t, err)
		digests = append(digests, digest)
	}
	return digests
}

func requirePendingEqual(t *testing.T, want, got stripe.Pending) {
	t.Helper()
	require.True(t, want.Deadline.Equal(got.Deadline), "deadline")
	got.Deadline = want.Deadline
	require.Equal(t, want, got)
}

func TestStripeStore(t *testing.T) {
	for _, k := range storeKinds {
		t.Run(string(k), func(t *testing.T) {
			s := makeStore(t, k)

			t.Run("stores a pending stripe", func(t *testing.T) {
				pending := newPending(t, 3)
				require.NoError(t, s.AddPending(t.Context(), pending))

				got, err := s.GetPending(t.Context(), pending.Task)
				require.NoError(t, err)
				requirePendingEqual(t, pending, got)
				require.False(t, got.Complete())

				require.ErrorIs(t, s.AddPending(t.Context(), pending), stripe.ErrPendingExists)

				_, err = s.GetPending(t.Context(), testutil.RandomCID(t))
				require.ErrorIs(t, err, stripe.ErrPendingNotFound)
			})

			t.Run("accepts pieces", func(t *testing.T) {
				pending := newPending(t, 3)
				require.NoError(t, s.AddPending(t.Context(), pending))

				digest := testutil.RandomMultihash(t)
				got, err := s.AcceptPiece(t.Context(), pending.Task, 1, digest)
				require.NoError(t, err)
				require.Nil(t, got.Pieces[0].Digest)
				require.Equal(t, digest, got.Pieces[1].Digest)
				require.Nil(t, got.Pieces[2].Digest)
				require.False(t, got.Complete())

				// The same accept again changes nothing.
				again, err := s.AcceptPiece(t.Context(), pending.Task, 1, digest)
				require.NoError(t, err)
				requirePendingEqual(t, got, again)

				_, err = s.AcceptPiece(t.Context(), pending.Task, 1, testutil.RandomMultihash(t))
				require.ErrorIs(t, err, stripe.ErrPieceAccepted)
				_, err = s.AcceptPiece(t.Context(), pending.Task, 3, digest)
				require.ErrorIs(t, err, stripe.ErrSlotNotFound)
				_, err = s.AcceptPiece(t.Context(), testutil.RandomCID(t), 0, digest)
				require.ErrorIs(t, err, stripe.ErrPendingNotFound)

				stored, err := s.GetPending(t.Context(), pending.Task)
				require.NoError(t, err)
				requirePendingEqual(t, got, stored)
			})

			t.Run("one of the accepts made together sees every piece", func(t *testing.T) {
				pending := newPending(t, 8)
				require.NoError(t, s.AddPending(t.Context(), pending))

				var wg sync.WaitGroup
				complete := make([]bool, len(pending.Pieces))
				errs := make([]error, len(pending.Pieces))
				for slot := range pending.Pieces {
					digest := testutil.RandomMultihash(t)
					wg.Go(func() {
						got, err := s.AcceptPiece(t.Context(), pending.Task, slot, digest)
						complete[slot], errs[slot] = got.Complete(), err
					})
				}
				wg.Wait()

				count := 0
				for slot := range pending.Pieces {
					require.NoError(t, errs[slot])
					if complete[slot] {
						count++
					}
				}
				require.Equal(t, 1, count)
			})

			t.Run("removes a pending stripe", func(t *testing.T) {
				pending := newPending(t, 2)
				require.NoError(t, s.AddPending(t.Context(), pending))
				digest := testutil.RandomMultihash(t)
				_, err := s.AcceptPiece(t.Context(), pending.Task, 0, digest)
				require.NoError(t, err)

				removed, err := s.RemovePending(t.Context(), pending.Task)
				require.NoError(t, err)
				require.Equal(t, digest, removed.Pieces[0].Digest)
				require.Nil(t, removed.Pieces[1].Digest)

				_, err = s.GetPending(t.Context(), pending.Task)
				require.ErrorIs(t, err, stripe.ErrPendingNotFound)
				_, err = s.RemovePending(t.Context(), pending.Task)
				require.ErrorIs(t, err, stripe.ErrPendingNotFound)
			})

			t.Run("completes a stripe", func(t *testing.T) {
				pending := newPending(t, 3)
				require.NoError(t, s.AddPending(t.Context(), pending))
				link, record := testutil.RandomCID(t), []byte("record")

				_, _, err := s.Complete(t.Context(), pending.Task, link, record)
				require.ErrorIs(t, err, stripe.ErrIncomplete)

				digests := acceptAll(t, s, pending)
				stored, inserted, err := s.Complete(t.Context(), pending.Task, link, record)
				require.NoError(t, err)
				require.True(t, inserted)
				require.Equal(t, pending.Space, stored.Space)
				require.Equal(t, link, stored.Stripe)
				require.Equal(t, record, stored.Record)
				require.Equal(t, pending.Task, stored.Cause)
				require.False(t, stored.InsertedAt.IsZero())
				require.Len(t, stored.Pieces, 3)
				for slot, piece := range stored.Pieces {
					require.Equal(t, pending.Pieces[slot].Provider, piece.Provider)
					require.Equal(t, digests[slot], piece.Digest)
				}

				got, err := s.Get(t.Context(), pending.Space, link)
				require.NoError(t, err)
				require.Equal(t, stored.Pieces, got.Pieces)
				require.Equal(t, record, got.Record)

				// The pending stripe is gone, and the stripe is the space's alone.
				_, err = s.GetPending(t.Context(), pending.Task)
				require.ErrorIs(t, err, stripe.ErrPendingNotFound)
				_, _, err = s.Complete(t.Context(), pending.Task, link, record)
				require.ErrorIs(t, err, stripe.ErrPendingNotFound)
				_, err = s.Get(t.Context(), testutil.RandomDID(t), link)
				require.ErrorIs(t, err, stripe.ErrStripeNotFound)
			})

			t.Run("tells whether a stripe has a piece on a node", func(t *testing.T) {
				pending := newPending(t, 3)
				require.NoError(t, s.AddPending(t.Context(), pending))
				link := testutil.RandomCID(t)
				node := pending.Pieces[0].Provider

				digests := acceptAll(t, s, pending)
				held, err := s.HoldsPiece(t.Context(), pending.Space, node, digests[0])
				require.NoError(t, err)
				require.False(t, held, "a pending stripe is not one the space holds")

				_, _, err = s.Complete(t.Context(), pending.Task, link, []byte("record"))
				require.NoError(t, err)
				held, err = s.HoldsPiece(t.Context(), pending.Space, node, digests[0])
				require.NoError(t, err)
				require.True(t, held)

				has, err := s.HasPiece(t.Context(), pending.Space, digests[1])
				require.NoError(t, err)
				require.True(t, has)
				has, err = s.HasPiece(t.Context(), testutil.RandomDID(t), digests[1])
				require.NoError(t, err)
				require.False(t, has, "another space")
				has, err = s.HasPiece(t.Context(), pending.Space, testutil.RandomMultihash(t))
				require.NoError(t, err)
				require.False(t, has, "another digest")

				for name, miss := range map[string]func() (bool, error){
					"another space": func() (bool, error) {
						return s.HoldsPiece(t.Context(), testutil.RandomDID(t), node, digests[0])
					},
					"another node": func() (bool, error) {
						return s.HoldsPiece(t.Context(), pending.Space, testutil.RandomDID(t), digests[0])
					},
					"another digest": func() (bool, error) {
						return s.HoldsPiece(t.Context(), pending.Space, node, testutil.RandomMultihash(t))
					},
				} {
					held, err := miss()
					require.NoError(t, err)
					require.False(t, held, name)
				}

				_, err = s.Remove(t.Context(), pending.Space, link)
				require.NoError(t, err)
				held, err = s.HoldsPiece(t.Context(), pending.Space, node, digests[0])
				require.NoError(t, err)
				require.False(t, held)
			})

			t.Run("keeps the stripe a space already holds", func(t *testing.T) {
				first := newPending(t, 2)
				require.NoError(t, s.AddPending(t.Context(), first))
				acceptAll(t, s, first)
				link, record := testutil.RandomCID(t), []byte("record")
				held, inserted, err := s.Complete(t.Context(), first.Task, link, record)
				require.NoError(t, err)
				require.True(t, inserted)

				second := newPending(t, 2)
				second.Space = first.Space
				require.NoError(t, s.AddPending(t.Context(), second))
				acceptAll(t, s, second)
				got, inserted, err := s.Complete(t.Context(), second.Task, link, record)
				require.NoError(t, err)
				require.False(t, inserted)
				require.Equal(t, first.Task, got.Cause)
				require.Equal(t, held.Pieces, got.Pieces)

				_, err = s.GetPending(t.Context(), second.Task)
				require.ErrorIs(t, err, stripe.ErrPendingNotFound)

				// Another space stores the same stripe for itself.
				other := newPending(t, 2)
				require.NoError(t, s.AddPending(t.Context(), other))
				acceptAll(t, s, other)
				_, inserted, err = s.Complete(t.Context(), other.Task, link, record)
				require.NoError(t, err)
				require.True(t, inserted)
			})

			t.Run("shares no memory with its callers", func(t *testing.T) {
				pending := newPending(t, 2)
				require.NoError(t, s.AddPending(t.Context(), pending))

				// Changing what was given, or what came back, changes nothing stored.
				pending.Scheme.ReedSolomon.K = 99
				digests := []multihash.Multihash{testutil.RandomMultihash(t), testutil.RandomMultihash(t)}
				for slot, digest := range digests {
					given := slices.Clone(digest)
					got, err := s.AcceptPiece(t.Context(), pending.Task, slot, given)
					require.NoError(t, err)
					given[len(given)-1] ^= 0xff
					got.Pieces[slot].Digest[0] ^= 0xff
					got.Scheme.ReedSolomon.M = 99
				}
				got, err := s.GetPending(t.Context(), pending.Task)
				require.NoError(t, err)
				require.Equal(t, stripecmds.ReedSolomon(1, 1, 1024), got.Scheme)
				for slot, digest := range digests {
					require.Equal(t, digest, got.Pieces[slot].Digest)
				}

				link := testutil.RandomCID(t)
				stored, _, err := s.Complete(t.Context(), pending.Task, link, []byte("record"))
				require.NoError(t, err)
				stored.Pieces[0].Digest[0] ^= 0xff
				stored.Record[0] ^= 0xff
				held, err := s.Get(t.Context(), pending.Space, link)
				require.NoError(t, err)
				require.Equal(t, digests[0], held.Pieces[0].Digest)
				require.Equal(t, []byte("record"), held.Record)
			})

			t.Run("a completion made beside a removal returns a whole stripe", func(t *testing.T) {
				space, link, record := testutil.RandomDID(t), testutil.RandomCID(t), []byte("record")
				add := func() stripe.Pending {
					pending := newPending(t, 4)
					pending.Space = space
					require.NoError(t, s.AddPending(t.Context(), pending))
					acceptAll(t, s, pending)
					return pending
				}
				_, _, err := s.Complete(t.Context(), add().Task, link, record)
				require.NoError(t, err)

				for range 40 {
					pending := add()
					var (
						wg          sync.WaitGroup
						stored      stripe.Stripe
						completeErr error
						removeErr   error
					)
					wg.Go(func() { stored, _, completeErr = s.Complete(t.Context(), pending.Task, link, record) })
					wg.Go(func() { _, removeErr = s.Remove(t.Context(), space, link) })
					wg.Wait()

					require.NoError(t, completeErr)
					require.Len(t, stored.Pieces, 4)
					if removeErr != nil {
						require.ErrorIs(t, removeErr, stripe.ErrStripeNotFound)
					}
					// Whichever went first, the next round starts with the stripe held.
					if _, err := s.Get(t.Context(), space, link); err != nil {
						require.ErrorIs(t, err, stripe.ErrStripeNotFound)
						_, _, err := s.Complete(t.Context(), add().Task, link, record)
						require.NoError(t, err)
					}
				}
			})

			t.Run("removes a stripe", func(t *testing.T) {
				pending := newPending(t, 2)
				require.NoError(t, s.AddPending(t.Context(), pending))
				acceptAll(t, s, pending)
				link := testutil.RandomCID(t)
				stored, _, err := s.Complete(t.Context(), pending.Task, link, []byte("record"))
				require.NoError(t, err)

				removed, err := s.Remove(t.Context(), pending.Space, link)
				require.NoError(t, err)
				require.Equal(t, stored.Pieces, removed.Pieces)

				_, err = s.Get(t.Context(), pending.Space, link)
				require.ErrorIs(t, err, stripe.ErrStripeNotFound)
				_, err = s.Remove(t.Context(), pending.Space, link)
				require.ErrorIs(t, err, stripe.ErrStripeNotFound)

				// A stripe completed after the removal is stored afresh.
				again := newPending(t, 2)
				again.Space = pending.Space
				require.NoError(t, s.AddPending(t.Context(), again))
				acceptAll(t, s, again)
				fresh, inserted, err := s.Complete(t.Context(), again.Task, link, []byte("record"))
				require.NoError(t, err)
				require.True(t, inserted)
				require.Equal(t, again.Task, fresh.Cause)
			})
		})
	}
}
