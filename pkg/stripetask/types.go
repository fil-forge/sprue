package stripetask

// Put is what one concluded /http/put of a stripe reported for its slot.
type Put struct {
	// Slot is the slot the put filled.
	Slot uint64 `cborgen:"slot"`
	// Digest is the digest of the bytes sent. It is nil for a put that
	// failed, or that reported no digest of the stripe's hash function.
	Digest []byte `cborgen:"digest,omitempty"`
}

// PutArgs are the arguments of the [ActionPut] task.
type PutArgs struct {
	Puts []Put `cborgen:"puts"`
}
