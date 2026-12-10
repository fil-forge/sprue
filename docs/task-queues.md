# Task queues

Sprue's durable work runs on the libforge task runner
(`libforge/taskrunner`), in Postgres. This page lists the queues, what a
subject is on each, and every action with its arguments, result and retries.

The queues are named in `pkg/taskqueue`. The actions and their handlers are in
`pkg/stripetask`, and the argument types in `pkg/stripetask/types.go`.
Arguments are CBOR maps. A result is a CBOR map only where its type is named;
the others are described with their action. The runner needs Postgres, so nothing
here runs on the memory backend.

## How the runner behaves

- A **subject** is what a task works on. Tasks with the same subject on one
  queue run one at a time, on whichever instance takes them.
- A task can run a **child** on another queue and wait for it. The child's
  writes commit with the parent's, and the child's subject stays leased until
  the parent commits. That is how a task takes a turn on a second subject.
- A task may run children only on queues listed after its own, in the order
  below. Leases are therefore always taken in the same order.
- A handler's writes commit when the task ends. A handler that must record
  something before it calls a storage node commits early with a checkpoint,
  which keeps its leases.
- An action with no retry policy fails for good on an error.

## Queues

| Queue | Subject | Workers per instance, by default |
|---|---|---|
| `queue-stripe` | The `/stripe/add` task link of the stripe | 4 |
| `queue-space-stripe` | `<space DID>/<stripe link>` | 8 |
| `queue-space-node-piece` | `<space DID>/<provider DID>/<piece digest>` | 16 |

The worker counts are set under `storage.postgres.task_workers` in the
configuration: `stripe`, `space_stripe` and `space_node_piece`.

- **`queue-stripe`** holds the work on a stripe from its allocation until it
  is forgotten. A stripe has no link until every piece has a digest, so the
  subject is the task that asked for it.
- **`queue-space-stripe`** holds the work on a stored stripe in one space.
  Accepting and removing the same stripe in the same space never overlap.
- **`queue-space-node-piece`** holds the work on one claim: a piece that one
  storage node keeps for one space. Accepting a piece and releasing its claim
  never overlap.

## Actions on `queue-stripe`

### `queue-stripe.allocate`

Allocates the pieces of the stripe a `/stripe/add` asks for, stores the stripe
as pending, and queues its deadline. A stripe that an earlier delivery of the
same add allocated is answered from its row.

- **Submitted by:** the `/stripe/add` handler, which waits for the result.
- **Arguments (`AllocateArgs`):**
  - `space`: the space DID.
  - `arguments`: the encoded arguments of the `/stripe/add`.
  - `cause`: the `/stripe/add` invocation and the delegations that prove it,
    as an encoded container.
- **Result (`AllocateResult`):**
  - `accept`: the link of the `/stripe/accept` task that completes the stripe.
  - `message`: an encoded container of the tasks issued for the stripe and the
    receipts of its allocations. For a stripe allocated earlier it also has
    the receipts of the puts concluded since, and the outcome once decided.
  - `failure`: the name of the failure when the stripe could not be allocated.
    `accept` and `message` are then empty.
- **Timing:** the task expires if it has not started within a minute, or by
  the caller's own deadline if that is sooner. An add whose caller has gone is
  cancelled if it has not started.
- **Retries:** none.
- **Queues:** `queue-stripe.accept` at the stripe's deadline.

### `queue-stripe.put`

Records what concluded `/http/put` tasks reported for the slots of one pending
stripe. Each report is checked against the put issued for its slot. The first
report for a slot stands.

- **Submitted by:** the handler that concludes puts, once for each stripe in a
  batch. It waits for the result.
- **Arguments (`PutArgs`):**
  - `puts`: a list, each with `slot` (the slot the put filled) and `receipt`
    (the encoded receipt of the put).
- **Result:** the ID of the `queue-stripe.accept` task it queued, as its raw
  bytes, when every slot now has a report. Otherwise nothing.
- **Retries:** none.
- **Queues:** `queue-stripe.accept`, once every slot has a report.

### `queue-stripe.accept`

Runs the stripe's `/stripe/accept`. It has each storage node accept its piece
and stores the stripe in the space, or gives the stripe up, and issues the
receipt either way. The stripe is settled when it ends.

- **Submitted by:** `queue-stripe.put` when the last slot is reported, and
  `queue-stripe.allocate` for the deadline. The handler that concludes puts
  waits up to 30 seconds for the one its puts caused, to answer with the
  receipt.
- **Arguments (`AcceptArgs`):**
  - `expire`: true for the deadline. A stripe with a slot that still has no
    report is then given up on. One with every slot reported is accepted as
    usual, which is how a stripe whose earlier attempts ended in an error is
    tried once more, and it is given up on only if that fails too.
  - `accept`: the link of the `/stripe/accept` task of the stripe the task
    was queued for. A task that names another
    stripe's task does nothing.
- **Result:** the encoded outcome, which is the `/stripe/accept` receipt and
  the invocations it names.
- **Timing:** the deadline runs at the latest expiry of the stripe's upload
  addresses plus five minutes.
- **Retries:** 8 attempts, from 1 second up to a minute apart, when a storage
  node or the agent store cannot be reached. A stripe with a node that has
  not answered in any of them fails with `PieceNotAccepted`.
- **Runs as children:** `queue-space-stripe.hold` for the stripe's turn in its
  space, then `queue-space-node-piece.add` for each piece's turn on its node.
- **Queues:** `queue-space-node-piece.release` for every piece with a digest, when
  the stripe fails after its nodes were asked to accept. Which nodes accepted
  is not always known, and a node with no claim for the stripe has nothing to
  drop. Also `queue-stripe.forget`.

### `queue-stripe.forget`

Deletes the rows of a settled stripe.

- **Submitted by:** `queue-stripe.accept`.
- **Arguments (`ForgetArgs`):**
  - `accept`: the link of the `/stripe/accept` task of the stripe that
    settled. The task leaves a row with another.
- **Result:** none.
- **Timing:** runs at the later of two times: when the `/stripe/add` expires
  (an add is refused unless it expires within an hour), and the stripe's
  deadline, which is five minutes after its last upload address stops taking
  bytes.
- **Retries:** 12 attempts, from a minute up to an hour apart.

## Actions on `queue-space-stripe`

### `queue-space-stripe.hold`

Takes a stripe's turn in its space for the task that runs it, and says whether
the space holds the stripe.

- **Submitted by:** `queue-stripe.accept`, only as a child.
- **Arguments (`HoldArgs`):** `space` and `stripe`, as the subject names them.
- **Result:** the link of the `/stripe/add` task that stored the stripe, as
  text, or
  nothing when the space does not hold it.
- **Retries:** none.

### `queue-space-stripe.remove`

Removes a stripe from a space and queues the release of each piece, in one
commit. Removing a stripe the space does not hold does nothing.

- **Submitted by:** the `/stripe/remove` handler, which waits for it.
- **Arguments (`RemoveArgs`):**
  - `space` and `stripe`, as the subject names them.
  - `cause`: the `/stripe/remove` invocation and the delegations that prove
    it, as an encoded container. The storage nodes are shown this container.
- **Result:** none.
- **Retries:** none.
- **Queues:** `queue-space-node-piece.release` for each piece.

## Actions on `queue-space-node-piece`

### `queue-space-node-piece.add`

Takes a piece's turn on its storage node for the task that runs it, which is
about to have the node accept the piece. The handler does nothing itself.

- **Submitted by:** `queue-stripe.accept`, only as a child. It waits behind a
  release of the same claim that is being tried again.
- **Arguments (`PieceArgs`):** `space`, `provider` and `digest`, as the
  subject names them.
- **Result:** none.
- **Retries:** none.

### `queue-space-node-piece.release`

Asks a storage node to release a space's claim on a piece, with a
`/blob/release` invocation. It does nothing when something else in the space
still relies on the claim: another stripe with the same piece on the node, a
pending stripe that is being accepted, or a blob with the same bytes there.

- **Submitted by:** `queue-space-stripe.remove` for a stripe that was removed,
  and `queue-stripe.accept` for a stripe that failed after its nodes were
  asked to accept.
- **Arguments (`ReleaseArgs`):**
  - `space`, `provider` and `digest`, as the subject names them.
  - `record`: the record of the stripe that was removed. Empty for a stripe
    that failed.
  - `cause`: what the node is shown, as an encoded container. For a removal,
    the `/stripe/remove` invocation and the delegations that prove it. For a
    failure, the `/stripe/accept` invocation with its receipt, and the
    stripe's `/stripe/add` with the delegations that prove it.
- **Result:** none.
- **Retries:** 6 attempts, from 1 second up to 8 seconds apart, when the node
  cannot be reached. A retry keeps the subject, since a failed attempt may
  already have released the claim. A node that refuses is not asked again.

## Changing a queue

- A new queue goes in `pkg/taskqueue`, in the list that fixes the order. The
  runner creates its tables at startup.
- A new action needs a constant, a handler registered in `stripetask.New`,
  and an argument type added to the generator in `pkg/stripetask/gen`. Run
  `(cd pkg/stripetask/gen && go run -tags codegen .)` after changing a type.
- Update this page in the same change.
