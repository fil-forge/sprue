-- +goose Up
-- +goose StatementBegin
-- accepting is set before any storage node is asked to accept a piece of the
-- stripe. From then until the stripe's outcome is decided its pieces count as
-- relied on, so a release of the same claim leaves it, and a stripe that then
-- fails releases what its nodes accepted.
ALTER TABLE stripe_pending ADD COLUMN accepting BOOLEAN NOT NULL DEFAULT FALSE;

-- cause is the /stripe/add invocation the stripe was allocated for and the
-- delegations that prove it, as an encoded container. A node that is asked to
-- release a piece of a stripe that failed is shown it.
--
-- No release adds a pending stripe without it, so any row here was left by a
-- development build.
DELETE FROM stripe_pending;
ALTER TABLE stripe_pending ADD COLUMN cause BYTEA NOT NULL;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE stripe_pending DROP COLUMN IF EXISTS cause;
ALTER TABLE stripe_pending DROP COLUMN IF EXISTS accepting;
-- +goose StatementEnd
