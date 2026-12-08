package agent

import (
	"bytes"
	"context"
	"fmt"

	blobcmds "github.com/fil-forge/libforge/commands/blob"
	"github.com/fil-forge/ucantone/did"
	"github.com/ipfs/go-cid"
)

// BlobProvider returns the storage node that holds the primary copy of the
// blob a /blob/add task stored. It follows the add's receipt: the receipt's
// site promise names the /blob/accept invocation, whose subject is the node.
func BlobProvider(ctx context.Context, store Store, add cid.Cid) (did.DID, error) {
	addRcpt, err := store.GetReceipt(ctx, add)
	if err != nil {
		return did.Undef, fmt.Errorf("getting receipt for blob registration: %w", err)
	}
	if addRcpt.Out().IsErr() {
		return did.Undef, fmt.Errorf("blob registration receipt contains failure")
	}

	o, _ := addRcpt.Out().Unpack()
	var addOK blobcmds.AddOK
	if err := addOK.UnmarshalCBOR(bytes.NewReader(o)); err != nil {
		return did.Undef, fmt.Errorf("unmarshaling add OK result: %w", err)
	}

	accInv, err := store.GetInvocation(ctx, addOK.Site.Task)
	if err != nil {
		return did.Undef, fmt.Errorf("getting invocation for blob accept: %w", err)
	}
	return accInv.Subject(), nil
}
