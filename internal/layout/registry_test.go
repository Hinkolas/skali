package layout

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestManagedRegistryStorage(t *testing.T) {
	t.Parallel()
	require.NoError(t, ValidateRegistryInit(""))
	require.NoError(t, ValidateRegistryInit(RegistryS3))
	require.ErrorContains(t, ValidateRegistryInit(RegistryFilesystem), "internal S3")
	for _, recorded := range []string{"", RegistryFilesystem} {
		require.NoError(t, ValidateRegistryBackend(recorded))
		require.ErrorContains(t, RequireRegistryS3(recorded), "migration")
	}
	require.NoError(t, RequireRegistryS3(RegistryS3))
	require.ErrorContains(t, RequireRegistryS3("unknown"), "unknown registry backend")
}
