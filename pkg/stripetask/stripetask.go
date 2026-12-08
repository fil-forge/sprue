//go:build !codegen

// Package stripetask holds the durable tasks that store a stripe, which run
// on the upload service's task queues.
package stripetask

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/fil-forge/libforge/digestutil"
	"github.com/fil-forge/libforge/taskrunner"
	"github.com/fil-forge/sprue/pkg/taskqueue"
	"github.com/ipfs/go-cid"
)

// ActionPut records what concluded /http/put tasks reported for the slots of
// one pending stripe. It runs on [taskqueue.Stripe], so the puts of a stripe
// are recorded one at a time and each sees the ones before it.
const ActionPut = "put"

// ErrUnavailable is returned when the storage backend has no task queues.
var ErrUnavailable = errors.New("stripes need the postgres storage backend")

// PutRecorder records the concluded puts of a pending stripe.
type PutRecorder interface {
	// RecordPuts records what each put reported for its slot of the stripe
	// that the /stripe/add task add allocated. The first report for a slot
	// stands, and a stripe that is no longer pending records nothing.
	RecordPuts(ctx context.Context, add cid.Cid, puts []Put) error
}

// Tasks runs the stripe tasks on a task runner.
type Tasks struct {
	runner *taskrunner.Runner
}

var _ PutRecorder = (*Tasks)(nil)

// New registers the stripe tasks' handlers with runner, which must not have
// started.
func New(runner *taskrunner.Runner) (*Tasks, error) {
	if err := runner.Handle(taskqueue.Stripe, ActionPut, recordPuts); err != nil {
		return nil, fmt.Errorf("registering %s.%s: %w", taskqueue.Stripe, ActionPut, err)
	}
	return &Tasks{runner: runner}, nil
}

func (t *Tasks) RecordPuts(ctx context.Context, add cid.Cid, puts []Put) error {
	var args bytes.Buffer
	if err := (&PutArgs{Puts: puts}).MarshalCBOR(&args); err != nil {
		return fmt.Errorf("encoding puts: %w", err)
	}
	_, err := t.runner.Run(ctx, taskrunner.Spec{
		Queue:   taskqueue.Stripe,
		Subject: taskqueue.StripeSubject(add),
		Action:  ActionPut,
		Args:    args.Bytes(),
	})
	if err != nil {
		return fmt.Errorf("recording stripe puts: %w", err)
	}
	return nil
}

// recordPuts is the [ActionPut] handler. Its subject is the stripe's
// /stripe/add task link.
func recordPuts(ctx context.Context, ex *taskrunner.Exec, task taskrunner.Task) ([]byte, error) {
	var args PutArgs
	if err := args.UnmarshalCBOR(bytes.NewReader(task.Args)); err != nil {
		return nil, fmt.Errorf("decoding puts: %w", err)
	}

	rows, err := ex.DB().Query(ctx, `
		SELECT slot, digest IS NOT NULL OR failed FROM stripe_pending_piece WHERE task = $1
	`, task.Subject)
	if err != nil {
		return nil, fmt.Errorf("reading pending stripe: %w", err)
	}
	defer rows.Close()
	// reported says whether each slot already has a report.
	reported := map[uint64]bool{}
	for rows.Next() {
		var slot int64
		var has bool
		if err := rows.Scan(&slot, &has); err != nil {
			return nil, fmt.Errorf("reading pending stripe: %w", err)
		}
		reported[uint64(slot)] = has
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading pending stripe: %w", err)
	}
	// A stripe that was accepted or given up on has no slots left to fill.
	if len(reported) == 0 {
		return nil, nil
	}

	for _, put := range args.Puts {
		has, ok := reported[put.Slot]
		if !ok {
			return nil, fmt.Errorf("stripe has no slot %d", put.Slot)
		}
		// The first report for a slot stands, in the table and in this task.
		if has {
			continue
		}
		reported[put.Slot] = true
		if put.Digest == nil {
			err = ex.Write(ctx, `
				UPDATE stripe_pending_piece SET failed = TRUE
				WHERE task = $1 AND slot = $2 AND digest IS NULL AND NOT failed
			`, task.Subject, int64(put.Slot))
		} else {
			err = ex.Write(ctx, `
				UPDATE stripe_pending_piece SET digest = $3
				WHERE task = $1 AND slot = $2 AND digest IS NULL AND NOT failed
			`, task.Subject, int64(put.Slot), digestutil.Format(put.Digest))
		}
		if err != nil {
			return nil, fmt.Errorf("recording put of slot %d: %w", put.Slot, err)
		}
	}
	return nil, nil
}

// Unavailable is the [PutRecorder] of a storage backend without task queues.
type Unavailable struct{}

func (Unavailable) RecordPuts(context.Context, cid.Cid, []Put) error { return ErrUnavailable }
