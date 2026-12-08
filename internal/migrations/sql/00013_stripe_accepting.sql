-- +goose Up
-- +goose StatementBegin
-- accepting is set before any storage node is asked to accept a piece of the
-- stripe. From then until the stripe's outcome is decided its pieces count as
-- relied on, so a release of the same claim leaves it, and a stripe that then
-- fails releases what its nodes accepted.
ALTER TABLE stripe_pending ADD COLUMN accepting BOOLEAN NOT NULL DEFAULT FALSE;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE stripe_pending DROP COLUMN IF EXISTS accepting;
-- +goose StatementEnd
