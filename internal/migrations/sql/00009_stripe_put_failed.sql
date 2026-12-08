-- +goose Up
-- failed marks a slot whose /http/put was concluded with a failure, or with no
-- digest of the stripe's hash function. A slot has a digest or is failed,
-- never both.
ALTER TABLE stripe_pending_piece ADD COLUMN failed BOOLEAN NOT NULL DEFAULT FALSE;

-- +goose Down
ALTER TABLE stripe_pending_piece DROP COLUMN failed;
