package stripetask

// Put is what one concluded /http/put of a stripe reported for its slot.
type Put struct {
	// Slot is the slot the put filled.
	Slot uint64 `cborgen:"slot"`
	// Digest is the digest of the bytes sent. It is nil for a put that
	// failed, or that reported no digest of the stripe's hash function.
	Digest []byte `cborgen:"digest,omitempty"`
	// Receipt is the encoded receipt that reported Digest.
	Receipt []byte `cborgen:"receipt,omitempty"`
}

// PutArgs are the arguments of the [ActionPut] task.
type PutArgs struct {
	Puts []Put `cborgen:"puts"`
}

// HoldArgs are the arguments of the [ActionHold] task: the stripe and the
// space its subject names.
type HoldArgs struct {
	Space  string `cborgen:"space"`
	Stripe string `cborgen:"stripe"`
}
