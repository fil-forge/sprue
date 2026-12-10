-- +goose Up
-- +goose StatementBegin
-- A stripe being added: one row from the /stripe/add that allocates its
-- pieces until every piece is accepted or the deadline passes. task is the
-- /stripe/add task link, and scheme is the DAG-CBOR scheme from its
-- arguments.
--
-- accept is the /stripe/accept task the stripe's receipt is issued for.
--
-- expires_at is the stripe's deadline: when it is given up on if it is still
-- incomplete. It is the latest expiry of its allocations' upload addresses
-- and a grace period for accepts in flight, and is not the expiry of the
-- /stripe/add invocation.
--
-- issued is the tasks issued for the stripe and the receipts of its
-- allocations, as an encoded container: each slot's /blob/allocate with its
-- receipt, its /http/put and its /blob/accept, and the /stripe/accept. The
-- stripe is settled from it, and a /stripe/add delivered again is answered
-- with it.
--
-- outcome is the stripe's /stripe/accept receipt with the invocations it
-- names, as an encoded container. It is set once the outcome is decided.
--
-- settled_at is when the outcome was published. A settled stripe is kept so
-- that its /stripe/add, delivered again, is answered as it was: until that
-- invocation expires, and for no longer than a day.
--
-- accepting is set before any storage node is asked to accept a piece of the
-- stripe. From then until the stripe's outcome is decided its pieces count as
-- relied on, so a release of the same claim leaves it, and a stripe that then
-- fails releases what its nodes accepted.
--
-- cause is the /stripe/add invocation the stripe was allocated for and the
-- delegations that prove it, as an encoded container. A node that is asked to
-- release a piece of a stripe that failed is shown it.
CREATE TABLE stripe_pending (
    task        TEXT        PRIMARY KEY,
    space       TEXT        NOT NULL,
    accept      TEXT        NOT NULL,
    scheme      BYTEA       NOT NULL,
    size        BIGINT      NOT NULL,
    expires_at  TIMESTAMPTZ NOT NULL,
    outcome     BYTEA,
    accepting   BOOLEAN     NOT NULL DEFAULT FALSE,
    cause       BYTEA       NOT NULL,
    issued      BYTEA       NOT NULL,
    settled_at  TIMESTAMPTZ,
    inserted_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- The storage node allocated for each slot of a pending stripe. digest is
-- NULL until the node accepts the slot's piece.
--
-- allocation is the slot's /blob/allocate task, which its storage node is
-- asked to reject when the stripe is given up on.
--
-- failed marks a slot whose /http/put was concluded with a failure, or with no
-- digest of the stripe's hash function. A slot has a digest or is failed,
-- never both.
--
-- put is the receipt of the slot's /http/put, set when the put is concluded.
-- The storage node is shown the receipt that reported digest when it is asked
-- to accept the piece.
CREATE TABLE stripe_pending_piece (
    task     TEXT    NOT NULL REFERENCES stripe_pending (task) ON DELETE CASCADE,
    slot     INTEGER NOT NULL,
    provider TEXT    NOT NULL,
    allocation TEXT  NOT NULL,
    digest   TEXT,
    failed   BOOLEAN NOT NULL DEFAULT FALSE,
    put      BYTEA,
    PRIMARY KEY (task, slot)
);

-- Finds the pieces of pending stripes that rely on one storage node's claim,
-- which are counted before the claim is released.
CREATE INDEX stripe_pending_piece_claim ON stripe_pending_piece (digest, provider);

-- Finds the slot a concluded /http/put filled, by the allocation the put
-- sends to.
CREATE INDEX stripe_pending_piece_allocation ON stripe_pending_piece (allocation);

-- A complete stripe a space holds. stripe is S, the link of record, which is
-- the DAG-CBOR stripe record. cause is the /stripe/add task link.
CREATE TABLE stripe (
    space       TEXT        NOT NULL,
    stripe      TEXT        NOT NULL,
    record      BYTEA       NOT NULL,
    cause       TEXT        NOT NULL,
    inserted_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (space, stripe)
);

-- Placement: the storage node that holds each slot's piece of a stripe.
--
-- site is the node's location commitment for the piece, as an encoded
-- invocation. A space that adds a stripe it already holds is answered with it.
CREATE TABLE stripe_piece (
    space    TEXT    NOT NULL,
    stripe   TEXT    NOT NULL,
    slot     INTEGER NOT NULL,
    provider TEXT    NOT NULL,
    digest   TEXT    NOT NULL,
    site     BYTEA   NOT NULL,
    PRIMARY KEY (space, stripe, slot),
    FOREIGN KEY (space, stripe) REFERENCES stripe (space, stripe) ON DELETE CASCADE
);

-- Finds the pieces of a space's stripes by digest, and with the provider the
-- pieces that rely on one storage node's claim, which are counted before the
-- claim is released.
CREATE INDEX stripe_piece_claim ON stripe_piece (space, digest, provider);

-- The stripes with a piece on a node, for repair when the node is lost.
CREATE INDEX stripe_piece_provider ON stripe_piece (provider, space, stripe);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE IF EXISTS stripe_piece;
DROP TABLE IF EXISTS stripe;
DROP TABLE IF EXISTS stripe_pending_piece;
DROP TABLE IF EXISTS stripe_pending;
-- +goose StatementEnd
