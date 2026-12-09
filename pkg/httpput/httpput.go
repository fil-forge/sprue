// Package httpput issues the /http/put invocations a client concludes after
// sending bytes to a storage node.
package httpput

import (
	"crypto/ed25519"
	"fmt"

	blobcmds "github.com/fil-forge/libforge/commands/blob"
	httpcmds "github.com/fil-forge/libforge/commands/http"
	"github.com/fil-forge/ucantone/ipld/datamodel"
	"github.com/fil-forge/ucantone/multikey"
	ed25519signer "github.com/fil-forge/ucantone/multikey/ed25519"
	"github.com/fil-forge/ucantone/ucan"
	"github.com/fil-forge/ucantone/ucan/invocation"
	"github.com/fil-forge/ucantone/ucan/promise"
	"github.com/ipfs/go-cid"
	"github.com/multiformats/go-multihash"
)

// Key derives the did:key principal that issues a /http/put and signs its
// receipt from a multihash, so that anyone who knows the multihash can sign
// the receipt.
func Key(source multihash.Multihash) (multikey.Issuer, error) {
	if len(source) < ed25519.SeedSize {
		return nil, fmt.Errorf("expected []byte with length %d, got %d", ed25519.SeedSize, len(source))
	}
	seed := source[len(source)-ed25519.SeedSize:]
	key, err := ed25519signer.FromRaw(seed)
	if err != nil {
		return nil, fmt.Errorf("failed to create ed25519 signer: %w", err)
	}
	return multikey.KeyIssuer(key), nil
}

// Invoke issues the /http/put that sends blob to the storage node that made
// allocation, and returns it with the key that issued it.
//
// The key derives from the blob's digest, so that any actor with the blob
// can issue the put's receipt. A blob named without its digest derives it
// from cause instead, the task that added it, which only the adding client
// knows.
func Invoke(blob blobcmds.BlobSpec, cause cid.Cid, allocation cid.Cid) (ucan.Invocation, multikey.Issuer, error) {
	source := cause.Hash()
	if digest, ok := blob.Digest(); ok {
		source = digest
	}
	key, err := Key(source)
	if err != nil {
		return nil, nil, err
	}
	inv, err := httpcmds.Put.Invoke(
		key,
		key.DID(),
		&httpcmds.PutArguments{
			Body:        blob,
			Destination: promise.AwaitOK{Task: allocation},
		},
		invocation.WithAudience(key.DID()),
		// The keys are embedded for the client to sign the receipt with. A
		// client could derive them as they are derived here, and embedding
		// them leaves room to issue one-off principals instead.
		invocation.WithMetadata(
			datamodel.Map{
				"keys": datamodel.Map{
					"id": key.DID().String(),
					"keys": datamodel.Map{
						key.DID().String(): key.Bytes(),
					},
				},
			},
		),
	)
	if err != nil {
		return nil, nil, fmt.Errorf("invoking %q: %w", httpcmds.Put, err)
	}
	return inv, key, nil
}
