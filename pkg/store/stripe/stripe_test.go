package stripe_test

import (
	"bytes"
	"runtime"
	"testing"
	"time"

	stripecmds "github.com/fil-forge/libforge/commands/stripe"
	"github.com/fil-forge/libforge/digestutil"
	"github.com/fil-forge/sprue/internal/testutil"
	"github.com/fil-forge/sprue/pkg/store/stripe"
	stripememory "github.com/fil-forge/sprue/pkg/store/stripe/memory"
	stripepostgres "github.com/fil-forge/sprue/pkg/store/stripe/postgres"
	"github.com/fil-forge/ucantone/did"
	"github.com/ipfs/go-cid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/multiformats/go-multihash"
	"github.com/stretchr/testify/require"
)

// newPool returns a migrated Postgres, and skips the test where Docker is
// not available. CI on Linux always has Docker.
func newPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	if !testutil.IsDockerAvailable(t) {
		if testutil.IsRunningInCI(t) && runtime.GOOS == "linux" {
			t.Fatalf("docker is expected in CI linux testing environments, but wasn't found")
		}
		t.SkipNow()
	}
	return testutil.CreateSharedPostgres(t)
}

// insertPending writes a pending stripe as the stripe tasks do.
func insertPending(t *testing.T, pool *pgxpool.Pool, pending stripe.Pending) {
	t.Helper()
	var scheme bytes.Buffer
	require.NoError(t, pending.Scheme.MarshalCBOR(&scheme))
	_, err := pool.Exec(t.Context(), `
		INSERT INTO stripe_pending (task, space, accept, scheme, size, expires_at, cause, issued)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
	`, pending.Task.String(), pending.Space.String(), pending.Accept.String(), scheme.Bytes(), int64(pending.Size), pending.Deadline, []byte{}, []byte{})
	require.NoError(t, err)
	for slot, piece := range pending.Pieces {
		var digest *string
		if piece.Digest != nil {
			formatted := digestutil.Format(piece.Digest)
			digest = &formatted
		}
		_, err := pool.Exec(t.Context(), `
			INSERT INTO stripe_pending_piece (task, slot, provider, allocation, digest, failed)
			VALUES ($1, $2, $3, $4, $5, $6)
		`, pending.Task.String(), slot, piece.Provider.String(), piece.Allocation.String(), digest, piece.Failed)
		require.NoError(t, err)
	}
}

// insertStripe writes a stripe a space holds as the stripe tasks do, with a
// piece of the given digest on each provider, in slot order.
func insertStripe(t *testing.T, pool *pgxpool.Pool, space did.DID, link cid.Cid, record []byte, cause cid.Cid, providers []did.DID, digests []multihash.Multihash) {
	t.Helper()
	_, err := pool.Exec(t.Context(), `
		INSERT INTO stripe (space, stripe, record, cause) VALUES ($1, $2, $3, $4)
	`, space.String(), link.String(), record, cause.String())
	require.NoError(t, err)
	for slot, provider := range providers {
		_, err := pool.Exec(t.Context(), `
			INSERT INTO stripe_piece (space, stripe, slot, provider, digest, site) VALUES ($1, $2, $3, $4, $5, $6)
		`, space.String(), link.String(), slot, provider.String(), digestutil.Format(digests[slot]), []byte("site"))
		require.NoError(t, err)
	}
}

func TestPostgresStore(t *testing.T) {
	pool := newPool(t)
	s := stripepostgres.New(pool)
	ctx := t.Context()

	t.Run("gets a pending stripe", func(t *testing.T) {
		pending := stripe.Pending{
			Task:     testutil.RandomCID(t),
			Space:    testutil.RandomDID(t),
			Accept:   testutil.RandomCID(t),
			Scheme:   stripecmds.ReedSolomon(2, 1, 1024),
			Size:     4096,
			Deadline: time.Now().Add(time.Hour).UTC().Truncate(time.Millisecond),
			Pieces: []stripe.Piece{
				// A slot whose put is not concluded, one that reported a
				// digest, and one whose put failed.
				{Provider: testutil.RandomDID(t), Allocation: testutil.RandomCID(t)},
				{Provider: testutil.RandomDID(t), Allocation: testutil.RandomCID(t), Digest: testutil.RandomMultihash(t)},
				{Provider: testutil.RandomDID(t), Allocation: testutil.RandomCID(t), Failed: true},
			},
		}
		insertPending(t, pool, pending)

		got, err := s.GetPending(ctx, pending.Task)
		require.NoError(t, err)
		require.True(t, pending.Deadline.Equal(got.Deadline))
		got.Deadline = pending.Deadline
		require.Equal(t, pending, got)

		_, err = s.GetPending(ctx, testutil.RandomCID(t))
		require.ErrorIs(t, err, stripe.ErrPendingNotFound)

		// A slot is found by the allocation that made it.
		unknown := testutil.RandomCID(t)
		slots, err := s.Slots(ctx, []cid.Cid{pending.Pieces[2].Allocation, unknown, pending.Pieces[0].Allocation})
		require.NoError(t, err)
		require.Equal(t, map[cid.Cid]stripe.Slot{
			pending.Pieces[0].Allocation: {Task: pending.Task, Slot: 0},
			pending.Pieces[2].Allocation: {Task: pending.Task, Slot: 2},
		}, slots)

		// A settled stripe's slots are still known, as settled.
		_, err = pool.Exec(ctx, `UPDATE stripe_pending SET settled_at = NOW() WHERE task = $1`, pending.Task.String())
		require.NoError(t, err)
		slots, err = s.Slots(ctx, []cid.Cid{pending.Pieces[0].Allocation})
		require.NoError(t, err)
		require.Equal(t, map[cid.Cid]stripe.Slot{
			pending.Pieces[0].Allocation: {Task: pending.Task, Slot: 0, Settled: true},
		}, slots)
	})

	t.Run("gets a stripe a space holds", func(t *testing.T) {
		space, link, cause := testutil.RandomDID(t), testutil.RandomCID(t), testutil.RandomCID(t)
		providers := []did.DID{testutil.RandomDID(t), testutil.RandomDID(t), testutil.RandomDID(t)}
		digests := []multihash.Multihash{testutil.RandomMultihash(t), testutil.RandomMultihash(t), testutil.RandomMultihash(t)}
		insertStripe(t, pool, space, link, []byte("record"), cause, providers, digests)

		got, err := s.Get(ctx, space, link)
		require.NoError(t, err)
		require.Equal(t, space, got.Space)
		require.Equal(t, link, got.Stripe)
		require.Equal(t, []byte("record"), got.Record)
		require.Equal(t, cause, got.Cause)
		require.False(t, got.InsertedAt.IsZero())
		require.Len(t, got.Pieces, 3)
		for slot, piece := range got.Pieces {
			require.Equal(t, providers[slot], piece.Provider)
			require.Equal(t, digests[slot], piece.Digest)
		}

		// The stripe is the space's alone.
		_, err = s.Get(ctx, testutil.RandomDID(t), link)
		require.ErrorIs(t, err, stripe.ErrStripeNotFound)
		_, err = s.Get(ctx, space, testutil.RandomCID(t))
		require.ErrorIs(t, err, stripe.ErrStripeNotFound)
	})

	t.Run("tells whether a stripe has a piece", func(t *testing.T) {
		space := testutil.RandomDID(t)
		providers := []did.DID{testutil.RandomDID(t), testutil.RandomDID(t)}
		digests := []multihash.Multihash{testutil.RandomMultihash(t), testutil.RandomMultihash(t)}
		insertStripe(t, pool, space, testutil.RandomCID(t), []byte("record"), testutil.RandomCID(t), providers, digests)

		// A digest a pending stripe's put reported is not a piece the space
		// holds.
		reported := testutil.RandomMultihash(t)
		insertPending(t, pool, stripe.Pending{
			Task: testutil.RandomCID(t), Space: space, Accept: testutil.RandomCID(t),
			Scheme: stripecmds.Copies(1), Size: 1, Deadline: time.Now().Add(time.Hour),
			Pieces: []stripe.Piece{{Provider: providers[0], Allocation: testutil.RandomCID(t), Digest: reported}},
		})

		for _, tc := range []struct {
			name     string
			space    did.DID
			provider did.DID
			digest   multihash.Multihash
			has      bool
			holds    bool
		}{
			{"the piece on its node", space, providers[0], digests[0], true, true},
			{"the piece on the node of another slot", space, providers[1], digests[0], true, false},
			{"another node", space, testutil.RandomDID(t), digests[0], true, false},
			{"another space", testutil.RandomDID(t), providers[0], digests[0], false, false},
			{"another digest", space, providers[0], testutil.RandomMultihash(t), false, false},
			{"a pending stripe's digest", space, providers[0], reported, false, false},
		} {
			has, err := s.HasPiece(ctx, tc.space, tc.digest)
			require.NoError(t, err)
			require.Equal(t, tc.has, has, tc.name)
			holds, err := s.HoldsPiece(ctx, tc.space, tc.provider, tc.digest)
			require.NoError(t, err)
			require.Equal(t, tc.holds, holds, tc.name)
		}
	})
}

// The memory backend cannot store a stripe, so its store finds none.
func TestMemoryStore(t *testing.T) {
	s := stripememory.New()
	ctx := t.Context()
	_, err := s.GetPending(ctx, testutil.RandomCID(t))
	require.ErrorIs(t, err, stripe.ErrPendingNotFound)
	_, err = s.Get(ctx, testutil.RandomDID(t), testutil.RandomCID(t))
	require.ErrorIs(t, err, stripe.ErrStripeNotFound)
	has, err := s.HasPiece(ctx, testutil.RandomDID(t), testutil.RandomMultihash(t))
	require.NoError(t, err)
	require.False(t, has)
	holds, err := s.HoldsPiece(ctx, testutil.RandomDID(t), testutil.RandomDID(t), testutil.RandomMultihash(t))
	require.NoError(t, err)
	require.False(t, holds)
}
