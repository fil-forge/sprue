package stripetask

// Put is what one concluded /http/put of a stripe reported for its slot.
type Put struct {
	// Slot is the slot the put filled.
	Slot uint64 `cborgen:"slot"`
	// Receipt is the encoded receipt of the put.
	Receipt []byte `cborgen:"receipt"`
}

// PutArgs are the arguments of the [ActionPut] task.
type PutArgs struct {
	Puts []Put `cborgen:"puts"`
}

// AcceptArgs are the arguments of the [ActionAccept] task.
type AcceptArgs struct {
	// Expire says the stripe's deadline has passed: a stripe still pending
	// is given up on.
	Expire bool `cborgen:"expire"`
	// Accept is the link of the /stripe/accept task of the stripe the task
	// was queued for. A /stripe/add that is allocated again after its
	// stripe was forgotten has another, and this task is not its own.
	Accept string `cborgen:"accept"`
}

// ForgetArgs are the arguments of the [ActionForget] task.
type ForgetArgs struct {
	// Accept is the link of the /stripe/accept task of the stripe that
	// settled. A /stripe/add that is allocated again after its stripe was
	// forgotten has another, and this task leaves its row.
	Accept string `cborgen:"accept"`
}

// RemoveArgs are the arguments of the [ActionRemove] task.
type RemoveArgs struct {
	Space  string `cborgen:"space"`
	Stripe string `cborgen:"stripe"`
	// Cause is the /stripe/remove invocation and the delegations that prove
	// it, as an encoded container. The storage nodes are shown this container.
	Cause []byte `cborgen:"cause"`
}

// PieceArgs are the arguments of the [ActionAdd] task: the piece its subject
// names.
type PieceArgs struct {
	Space    string `cborgen:"space"`
	Provider string `cborgen:"provider"`
	Digest   []byte `cborgen:"digest"`
}

// ReleaseArgs are the arguments of the [ActionRelease] task: the piece its
// subject names, and what its storage node is shown.
type ReleaseArgs struct {
	Space    string `cborgen:"space"`
	Provider string `cborgen:"provider"`
	Digest   []byte `cborgen:"digest"`
	// Record is the record of the stripe that was removed. A stripe that
	// failed has none.
	Record []byte `cborgen:"record"`
	// Cause is what the node is shown, as an encoded container: the
	// /stripe/remove invocation and the delegations that prove it, or the
	// /stripe/accept invocation of a stripe that failed with its receipt,
	// and the stripe's /stripe/add with the delegations that prove it.
	Cause []byte `cborgen:"cause"`
}

// HoldArgs are the arguments of the [ActionHold] task: the stripe and the
// space its subject names.
type HoldArgs struct {
	Space  string `cborgen:"space"`
	Stripe string `cborgen:"stripe"`
}

// AllocateArgs are the arguments of the [ActionAllocate] task.
type AllocateArgs struct {
	Space string `cborgen:"space"`
	// Arguments are the encoded arguments of the /stripe/add.
	Arguments []byte `cborgen:"arguments"`
	// Cause is the /stripe/add invocation and the delegations that prove
	// it, as an encoded container.
	Cause []byte `cborgen:"cause"`
}

// AllocateResult is the result of the [ActionAllocate] task.
type AllocateResult struct {
	// Accept is the link of the /stripe/accept task that completes the
	// stripe. It is empty when the stripe could not be allocated.
	Accept string `cborgen:"accept,omitempty"`
	// Message is the encoded container of the tasks issued for the stripe
	// and the receipts of its allocations. For a stripe that an earlier run
	// allocated it also carries the receipts of the puts concluded since,
	// and the stripe's outcome once it is decided.
	Message []byte `cborgen:"message,omitempty"`
	// Failure names why the stripe could not be allocated.
	Failure string `cborgen:"failure,omitempty"`
}
