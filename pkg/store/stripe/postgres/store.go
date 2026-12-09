// Package postgres provides a PostgreSQL-backed implementation of stripe.Store.
package postgres

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/fil-forge/libforge/digestutil"
	"github.com/fil-forge/sprue/pkg/store/stripe"
	"github.com/fil-forge/ucantone/did"
	"github.com/ipfs/go-cid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/multiformats/go-multihash"
)

type Store struct {
	pool *pgxpool.Pool
}

var _ stripe.Store = (*Store)(nil)

func New(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool}
}

func (s *Store) Initialize(ctx context.Context) error { return nil }

func (s *Store) GetPending(ctx context.Context, task cid.Cid) (stripe.Pending, error) {
	var pending stripe.Pending
	err := s.inSnapshot(ctx, func(tx pgx.Tx) error {
		var err error
		pending, err = getPending(ctx, tx, task)
		return err
	})
	if err != nil {
		return stripe.Pending{}, err
	}
	return pending, nil
}

func (s *Store) Get(ctx context.Context, space did.DID, link cid.Cid) (stripe.Stripe, error) {
	var stored stripe.Stripe
	err := s.inSnapshot(ctx, func(tx pgx.Tx) error {
		var err error
		stored, err = getStripe(ctx, tx, space, link)
		return err
	})
	if err != nil {
		return stripe.Stripe{}, err
	}
	return stored, nil
}

func (s *Store) inSnapshot(ctx context.Context, fn func(tx pgx.Tx) error) error {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return fmt.Errorf("beginning transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	return fn(tx)
}

// querier is the part of a pool and of a transaction the reads here use.
type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func getPending(ctx context.Context, q querier, task cid.Cid) (stripe.Pending, error) {
	query := `SELECT space, accept, scheme, size, expires_at FROM stripe_pending WHERE task = $1 AND settled_at IS NULL`
	var (
		spaceStr string
		accept   string
		scheme   []byte
		size     int64
		deadline time.Time
	)
	err := q.QueryRow(ctx, query, task.String()).Scan(&spaceStr, &accept, &scheme, &size, &deadline)
	if errors.Is(err, pgx.ErrNoRows) {
		return stripe.Pending{}, stripe.ErrPendingNotFound
	}
	if err != nil {
		return stripe.Pending{}, fmt.Errorf("getting pending stripe: %w", err)
	}
	pending := stripe.Pending{Task: task, Size: uint64(size), Deadline: deadline}
	if pending.Space, err = did.Parse(spaceStr); err != nil {
		return stripe.Pending{}, fmt.Errorf("parsing space DID: %w", err)
	}
	if pending.Accept, err = cid.Decode(accept); err != nil {
		return stripe.Pending{}, fmt.Errorf("parsing accept task: %w", err)
	}
	if err := pending.Scheme.UnmarshalCBOR(bytes.NewReader(scheme)); err != nil {
		return stripe.Pending{}, fmt.Errorf("decoding scheme: %w", err)
	}
	pending.Pieces, err = queryPieces(ctx, q, `
		SELECT provider, allocation, digest, failed FROM stripe_pending_piece WHERE task = $1 ORDER BY slot ASC
	`, task.String())
	if err != nil {
		return stripe.Pending{}, err
	}
	return pending, nil
}

func getStripe(ctx context.Context, q querier, space did.DID, link cid.Cid) (stripe.Stripe, error) {
	query := `SELECT record, cause, inserted_at FROM stripe WHERE space = $1 AND stripe = $2`
	stored := stripe.Stripe{Space: space, Stripe: link}
	var causeStr string
	err := q.QueryRow(ctx, query, space.String(), link.String()).Scan(&stored.Record, &causeStr, &stored.InsertedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return stripe.Stripe{}, stripe.ErrStripeNotFound
	}
	if err != nil {
		return stripe.Stripe{}, fmt.Errorf("getting stripe: %w", err)
	}
	if stored.Cause, err = cid.Parse(causeStr); err != nil {
		return stripe.Stripe{}, fmt.Errorf("parsing cause CID: %w", err)
	}
	stored.Pieces, err = queryPieces(ctx, q, `
		SELECT provider, NULL, digest, FALSE FROM stripe_piece WHERE space = $1 AND stripe = $2 ORDER BY slot ASC
	`, space.String(), link.String())
	if err != nil {
		return stripe.Stripe{}, err
	}
	return stored, nil
}

func queryPieces(ctx context.Context, q querier, query string, args ...any) ([]stripe.Piece, error) {
	rows, err := q.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("listing stripe pieces: %w", err)
	}
	defer rows.Close()

	var pieces []stripe.Piece
	for rows.Next() {
		var (
			providerStr string
			allocation  *string
			digestStr   *string
			failed      bool
		)
		if err := rows.Scan(&providerStr, &allocation, &digestStr, &failed); err != nil {
			return nil, fmt.Errorf("scanning stripe piece: %w", err)
		}
		provider, err := did.Parse(providerStr)
		if err != nil {
			return nil, fmt.Errorf("parsing provider DID: %w", err)
		}
		piece := stripe.Piece{Provider: provider, Failed: failed}
		if allocation != nil {
			if piece.Allocation, err = cid.Decode(*allocation); err != nil {
				return nil, fmt.Errorf("parsing allocation task: %w", err)
			}
		}
		if digestStr != nil {
			if piece.Digest, err = digestutil.Parse(*digestStr); err != nil {
				return nil, fmt.Errorf("parsing digest: %w", err)
			}
		}
		pieces = append(pieces, piece)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating stripe pieces: %w", err)
	}
	return pieces, nil
}

func (s *Store) Slots(ctx context.Context, allocations []cid.Cid) (map[cid.Cid]stripe.Slot, error) {
	if len(allocations) == 0 {
		return nil, nil
	}
	links := make([]string, len(allocations))
	for i, link := range allocations {
		links[i] = link.String()
	}
	rows, err := s.pool.Query(ctx, `
		SELECT p.allocation, p.task, p.slot, s.settled_at IS NOT NULL
		FROM stripe_pending_piece p JOIN stripe_pending s ON s.task = p.task
		WHERE p.allocation = ANY($1)
	`, links)
	if err != nil {
		return nil, fmt.Errorf("finding stripe slots: %w", err)
	}
	defer rows.Close()
	slots := map[cid.Cid]stripe.Slot{}
	for rows.Next() {
		var allocation, task string
		var slot int64
		var settled bool
		if err := rows.Scan(&allocation, &task, &slot, &settled); err != nil {
			return nil, fmt.Errorf("scanning stripe slot: %w", err)
		}
		link, err := cid.Decode(allocation)
		if err != nil {
			return nil, fmt.Errorf("parsing allocation task: %w", err)
		}
		add, err := cid.Decode(task)
		if err != nil {
			return nil, fmt.Errorf("parsing add task: %w", err)
		}
		slots[link] = stripe.Slot{Task: add, Slot: uint64(slot), Settled: settled}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating stripe slots: %w", err)
	}
	return slots, nil
}

func (s *Store) HoldsPiece(ctx context.Context, space did.DID, provider did.DID, digest multihash.Multihash) (bool, error) {
	var held bool
	err := s.pool.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM stripe_piece WHERE space = $1 AND provider = $2 AND digest = $3)
	`, space.String(), provider.String(), digestutil.Format(digest)).Scan(&held)
	if err != nil {
		return false, fmt.Errorf("checking for stripe piece: %w", err)
	}
	return held, nil
}

func (s *Store) HasPiece(ctx context.Context, space did.DID, digest multihash.Multihash) (bool, error) {
	var has bool
	err := s.pool.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM stripe_piece WHERE space = $1 AND digest = $2)
	`, space.String(), digestutil.Format(digest)).Scan(&has)
	if err != nil {
		return false, fmt.Errorf("checking for stripe piece: %w", err)
	}
	return has, nil
}
