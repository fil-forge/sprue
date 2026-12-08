-- +goose Up
-- +goose StatementBegin
-- A pending stripe names the tasks issued for it, so that it can be given up
-- on from these rows alone: accept is the /stripe/accept task its receipt is
-- issued for, and allocation is each slot's /blob/allocate task, which its
-- storage node is asked to reject.
--
-- No release adds a pending stripe without them, so any row here was left by
-- a development build.
DELETE FROM stripe_pending;
ALTER TABLE stripe_pending ADD COLUMN accept TEXT NOT NULL;
ALTER TABLE stripe_pending_piece ADD COLUMN allocation TEXT NOT NULL;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE stripe_pending_piece DROP COLUMN IF EXISTS allocation;
ALTER TABLE stripe_pending DROP COLUMN IF EXISTS accept;
-- +goose StatementEnd
