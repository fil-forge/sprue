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
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/multiformats/go-multihash"
)

const uniqueViolation = "23505"

type Store struct {
	pool *pgxpool.Pool
}

var _ stripe.Store = (*Store)(nil)

func New(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool}
}

func (s *Store) Initialize(ctx context.Context) error { return nil }

func (s *Store) AddPending(ctx context.Context, pending stripe.Pending) error {
	var scheme bytes.Buffer
	if err := pending.Scheme.MarshalCBOR(&scheme); err != nil {
		return fmt.Errorf("encoding scheme: %w", err)
	}
	return s.inTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO stripe_pending (task, space, accept, scheme, size, deadline)
			VALUES ($1, $2, $3, $4, $5, $6)
		`, pending.Task.String(), pending.Space.String(), pending.Accept.String(), scheme.Bytes(), int64(pending.Size), pending.Deadline); err != nil {
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == uniqueViolation {
				return stripe.ErrPendingExists
			}
			return fmt.Errorf("inserting pending stripe: %w", err)
		}
		for slot, piece := range pending.Pieces {
			if _, err := tx.Exec(ctx, `
				INSERT INTO stripe_pending_piece (task, slot, provider, allocation, digest)
				VALUES ($1, $2, $3, $4, $5)
			`, pending.Task.String(), slot, piece.Provider.String(), piece.Allocation.String(), formatDigest(piece.Digest)); err != nil {
				return fmt.Errorf("inserting pending stripe piece: %w", err)
			}
		}
		return nil
	})
}

func (s *Store) GetPending(ctx context.Context, task cid.Cid) (stripe.Pending, error) {
	var pending stripe.Pending
	err := s.inSnapshot(ctx, func(tx pgx.Tx) error {
		var err error
		pending, err = getPending(ctx, tx, task, false)
		return err
	})
	if err != nil {
		return stripe.Pending{}, err
	}
	return pending, nil
}

func (s *Store) AcceptPiece(ctx context.Context, task cid.Cid, slot int, digest multihash.Multihash) (stripe.Pending, error) {
	var pending stripe.Pending
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		// The row lock makes accepts of one stripe take turns, so the accept
		// of the last piece sees every other piece.
		var err error
		pending, err = getPending(ctx, tx, task, true)
		if err != nil {
			return err
		}
		if slot < 0 || slot >= len(pending.Pieces) {
			return stripe.ErrSlotNotFound
		}
		if existing := pending.Pieces[slot].Digest; existing != nil {
			if !bytes.Equal(existing, digest) {
				return stripe.ErrPieceAccepted
			}
			return nil
		}
		if _, err := tx.Exec(ctx, `
			UPDATE stripe_pending_piece SET digest = $1 WHERE task = $2 AND slot = $3
		`, digestutil.Format(digest), task.String(), slot); err != nil {
			return fmt.Errorf("accepting stripe piece: %w", err)
		}
		pending.Pieces[slot].Digest = digest
		return nil
	})
	if err != nil {
		return stripe.Pending{}, err
	}
	return pending, nil
}

func (s *Store) RemovePending(ctx context.Context, task cid.Cid) (stripe.Pending, error) {
	var pending stripe.Pending
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		var err error
		pending, err = getPending(ctx, tx, task, true)
		if err != nil {
			return err
		}
		return deletePending(ctx, tx, task)
	})
	if err != nil {
		return stripe.Pending{}, err
	}
	return pending, nil
}

func (s *Store) Complete(ctx context.Context, task cid.Cid, link cid.Cid, record []byte) (stripe.Stripe, bool, error) {
	var (
		stored   stripe.Stripe
		inserted bool
	)
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		pending, err := getPending(ctx, tx, task, true)
		if err != nil {
			return err
		}
		if !pending.Complete() {
			return stripe.ErrIncomplete
		}

		for {
			// A concurrent completion of the same stripe in the space holds
			// this statement until it commits, so the two take turns.
			tag, err := tx.Exec(ctx, `
				INSERT INTO stripe (space, stripe, record, cause)
				VALUES ($1, $2, $3, $4)
				ON CONFLICT (space, stripe) DO NOTHING
			`, pending.Space.String(), link.String(), record, task.String())
			if err != nil {
				return fmt.Errorf("inserting stripe: %w", err)
			}
			inserted = tag.RowsAffected() == 1
			if inserted {
				for slot, piece := range pending.Pieces {
					if _, err := tx.Exec(ctx, `
						INSERT INTO stripe_piece (space, stripe, slot, provider, digest)
						VALUES ($1, $2, $3, $4, $5)
					`, pending.Space.String(), link.String(), slot, piece.Provider.String(), digestutil.Format(piece.Digest)); err != nil {
						return fmt.Errorf("inserting stripe piece: %w", err)
					}
				}
			}
			// The lock keeps a removal out until this commits, so the stripe
			// returned is the one the space holds. A stripe that was there to
			// conflict with and is gone by now was removed in between: the
			// space no longer holds it, so store this one.
			stored, err = getStripe(ctx, tx, pending.Space, link, true)
			if errors.Is(err, stripe.ErrStripeNotFound) && !inserted {
				continue
			}
			if err != nil {
				return err
			}
			break
		}
		return deletePending(ctx, tx, task)
	})
	if err != nil {
		return stripe.Stripe{}, false, err
	}
	return stored, inserted, nil
}

func (s *Store) Get(ctx context.Context, space did.DID, link cid.Cid) (stripe.Stripe, error) {
	var stored stripe.Stripe
	err := s.inSnapshot(ctx, func(tx pgx.Tx) error {
		var err error
		stored, err = getStripe(ctx, tx, space, link, false)
		return err
	})
	if err != nil {
		return stripe.Stripe{}, err
	}
	return stored, nil
}

func (s *Store) Remove(ctx context.Context, space did.DID, link cid.Cid) (stripe.Stripe, error) {
	var stored stripe.Stripe
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		var err error
		stored, err = getStripe(ctx, tx, space, link, true)
		if err != nil {
			return err
		}
		// Its pieces go with it.
		if _, err := tx.Exec(ctx, `
			DELETE FROM stripe WHERE space = $1 AND stripe = $2
		`, space.String(), link.String()); err != nil {
			return fmt.Errorf("deleting stripe: %w", err)
		}
		return nil
	})
	if err != nil {
		return stripe.Stripe{}, err
	}
	return stored, nil
}

func (s *Store) inTx(ctx context.Context, fn func(tx pgx.Tx) error) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("beginning transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("committing transaction: %w", err)
	}
	return nil
}

// inSnapshot runs reads that must agree with each other, such as a stripe and
// its pieces, against one snapshot of the database.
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

func getPending(ctx context.Context, q querier, task cid.Cid, lock bool) (stripe.Pending, error) {
	query := `SELECT space, accept, scheme, size, deadline FROM stripe_pending WHERE task = $1`
	if lock {
		query += ` FOR UPDATE`
	}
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

func deletePending(ctx context.Context, tx pgx.Tx, task cid.Cid) error {
	// Its pieces go with it.
	if _, err := tx.Exec(ctx, `DELETE FROM stripe_pending WHERE task = $1`, task.String()); err != nil {
		return fmt.Errorf("deleting pending stripe: %w", err)
	}
	return nil
}

func getStripe(ctx context.Context, q querier, space did.DID, link cid.Cid, lock bool) (stripe.Stripe, error) {
	query := `SELECT record, cause, inserted_at FROM stripe WHERE space = $1 AND stripe = $2`
	if lock {
		query += ` FOR UPDATE`
	}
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

// formatDigest formats a digest for its column, NULL when there is none.
func formatDigest(digest multihash.Multihash) *string {
	if digest == nil {
		return nil
	}
	s := digestutil.Format(digest)
	return &s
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
