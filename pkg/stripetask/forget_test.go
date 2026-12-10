package stripetask

import (
	"math"
	"testing"
	"time"

	stripecmds "github.com/fil-forge/libforge/commands/stripe"
	"github.com/fil-forge/sprue/internal/testutil"
	"github.com/fil-forge/ucantone/errors"
	"github.com/fil-forge/ucantone/ucan"
	"github.com/fil-forge/ucantone/ucan/container"
	"github.com/fil-forge/ucantone/ucan/invocation"
	"github.com/stretchr/testify/require"
)

func TestForgetAt(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	space := testutil.RandomDID(t)
	// An add that expires in thirty seconds.
	addExpires := now.Add(30 * time.Second)
	add := testutil.Must(stripecmds.Add.Invoke(testutil.Alice, space, &stripecmds.AddArguments{Scheme: stripecmds.Copies(3), Size: 1024},
		invocation.WithExpiration(ucan.UnixTimestamp(addExpires.Unix()))))(t)
	cause := testutil.Must(container.Encode(container.Raw, container.New(container.WithInvocations(add))))(t)

	t.Run("keeps the stripe while its upload addresses take bytes", func(t *testing.T) {
		expires := now.Add(20 * time.Minute)
		require.Equal(t, expires, forgetAt(&pendingStripe{cause: cause, expires: expires}, now))
	})

	t.Run("keeps the stripe while its add can be delivered again", func(t *testing.T) {
		require.Equal(t, addExpires, forgetAt(&pendingStripe{cause: cause, expires: now.Add(time.Second)}, now))
	})

	t.Run("keeps a stripe whose add cannot be read for as long as an add may be valid", func(t *testing.T) {
		require.Equal(t, now.Add(MaxAddValidity+AddValiditySkew), forgetAt(&pendingStripe{cause: []byte("unreadable"), expires: now.Add(time.Second)}, now))
	})
}

func TestCheckAddExpiry(t *testing.T) {
	now := time.Now()
	at := func(d time.Duration) *ucan.UnixTimestamp {
		exp := ucan.UnixTimestamp(now.Add(d).Unix())
		return &exp
	}
	named := func(err error) string {
		var n errors.Named
		require.ErrorAs(t, err, &n)
		return n.Name()
	}

	require.NoError(t, CheckAddExpiry(at(30*time.Second), now))
	require.NoError(t, CheckAddExpiry(at(MaxAddValidity), now))
	// An issuer's clock may run a little ahead.
	require.NoError(t, CheckAddExpiry(at(MaxAddValidity+AddValiditySkew-time.Second), now))

	require.Equal(t, stripecmds.InvalidExpirationErrorName, named(CheckAddExpiry(nil, now)))
	require.Equal(t, stripecmds.InvalidExpirationErrorName, named(CheckAddExpiry(at(MaxAddValidity+AddValiditySkew+2*time.Second), now)))
	require.Equal(t, stripecmds.InvalidExpirationErrorName, named(CheckAddExpiry(at(24*time.Hour), now)))
	// The latest time there is, which a time.Time cannot hold.
	never := ucan.UnixTimestamp(math.MaxInt64)
	require.Equal(t, stripecmds.InvalidExpirationErrorName, named(CheckAddExpiry(&never, now)))
}
