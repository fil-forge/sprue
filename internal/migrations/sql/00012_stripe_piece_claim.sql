-- +goose Up
-- +goose StatementBegin
-- Finds the pieces that rely on one storage node's claim on a digest for a
-- space, which is counted before the claim is released.
CREATE INDEX stripe_piece_claim ON stripe_piece (space, provider, digest);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP INDEX IF EXISTS stripe_piece_claim;
-- +goose StatementEnd
