package stripetask

import (
	"testing"
	"time"

	stripecmds "github.com/fil-forge/libforge/commands/stripe"
	"github.com/fil-forge/sprue/internal/testutil"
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

	t.Run("keeps a stripe whose add does not expire for the retention period", func(t *testing.T) {
		forever := testutil.Must(stripecmds.Add.Invoke(testutil.Alice, space, &stripecmds.AddArguments{Scheme: stripecmds.Copies(3), Size: 1024}, invocation.WithNoExpiration()))(t)
		cause := testutil.Must(container.Encode(container.Raw, container.New(container.WithInvocations(forever))))(t)
		require.Equal(t, now.Add(SettledRetention), forgetAt(&pendingStripe{cause: cause, expires: now.Add(time.Second)}, now))
	})
}
