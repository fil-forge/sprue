-- +goose Up
-- +goose StatementBegin
-- paths maps a candidate's DID to its failure domain path, widest first
-- (region, site, enclosure, disk). A candidate with no path has no entry.
-- level is the index into each path that stripes are spread across, NULL for
-- a policy that stores no stripes.
ALTER TABLE routing_policy
    ADD COLUMN paths JSONB   NOT NULL DEFAULT '{}',
    ADD COLUMN level INTEGER;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE routing_policy
    DROP COLUMN IF EXISTS level,
    DROP COLUMN IF EXISTS paths;
-- +goose StatementEnd
