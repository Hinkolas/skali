package layout

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestResolveRegistryBackend(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		requested, recorded string
		initialized         bool
		want                string
	}{
		{"", "", false, ""},
		{RegistryS3, "", false, RegistryS3},
		{"", RegistryS3, true, RegistryS3},
		{RegistryS3, RegistryS3, true, RegistryS3},
		{RegistryFilesystem, "", true, ""},
		{"", "", true, ""},
	} {
		got, err := ResolveRegistryBackend(tc.requested, tc.recorded, tc.initialized)
		require.NoError(t, err)
		require.Equal(t, tc.want, got)
	}
	_, err := ResolveRegistryBackend(RegistryS3, "", true)
	require.ErrorContains(t, err, "migration")
	_, err = ResolveRegistryBackend(RegistryFilesystem, RegistryS3, true)
	require.ErrorContains(t, err, "migration")
	_, err = ResolveRegistryBackend("", "unknown", true)
	require.ErrorContains(t, err, "unknown registry backend")
}
