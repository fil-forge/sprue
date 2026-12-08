-- +goose Up
-- +goose StatementBegin
-- Finds the pieces of a space's stripes by digest, and with the provider the
-- pieces that rely on one storage node's claim, which are counted before the
-- claim is released.
CREATE INDEX stripe_piece_claim ON stripe_piece (space, digest, provider);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP INDEX IF EXISTS stripe_piece_claim;
-- +goose StatementEnd
