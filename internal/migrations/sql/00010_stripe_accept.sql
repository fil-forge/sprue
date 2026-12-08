-- +goose Up
-- +goose StatementBegin
-- put is the receipt of the slot's /http/put that reported digest, which the
-- storage node is shown when it is asked to accept the piece.
ALTER TABLE stripe_pending_piece ADD COLUMN put BYTEA;

-- outcome is the stripe's /stripe/accept receipt with the invocations it
-- names, as an encoded container. It is set once the outcome is decided, and
-- the row is deleted once it is published.
ALTER TABLE stripe_pending ADD COLUMN outcome BYTEA;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE stripe_pending DROP COLUMN IF EXISTS outcome;
ALTER TABLE stripe_pending_piece DROP COLUMN IF EXISTS put;
-- +goose StatementEnd
