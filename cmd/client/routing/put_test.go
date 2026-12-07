package routing

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseCandidate(t *testing.T) {
	const node = "did:web:piri.example.com"

	d, c, err := parseCandidate(node)
	require.NoError(t, err)
	require.Equal(t, node, d.String())
	require.Empty(t, c.Path)

	d, c, err = parseCandidate(node + "=us-east/site-1/enc-2/disk-7")
	require.NoError(t, err)
	require.Equal(t, node, d.String())
	require.Equal(t, []string{"us-east", "site-1", "enc-2", "disk-7"}, c.Path)

	for _, bad := range []string{"not-a-did", node + "=", node + "=us-east//enc-2", node + "=us-east/"} {
		_, _, err := parseCandidate(bad)
		require.Error(t, err, bad)
	}
}
