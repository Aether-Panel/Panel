package servers

import (
	"testing"

	"github.com/SkyPanel/SkyPanel/v3/pkg/skypanel"
	"github.com/stretchr/testify/require"
)

func TestDockerOptOutDoesNotConvertServerToHost(t *testing.T) {
	root := t.TempDir()
	server := skypanel.Server{Identifier: "test"}
	require.Contains(t, GetSupportedEnvironments(), "docker")
	host, err := CreateEnvironment("host", root, root, server)
	require.NoError(t, err)
	require.Equal(t, "host", host.Type)

	t.Setenv("SKYPANEL_DOCKER_ENABLED", "false")
	require.NotContains(t, GetSupportedEnvironments(), "docker")
	require.Contains(t, GetSupportedEnvironments(), "host")
	env, err := CreateEnvironment("docker", root, root, server)
	require.ErrorIs(t, err, ErrDockerDisabled)
	require.Nil(t, env)

	host, err = CreateEnvironment("host", root, root, server)
	require.NoError(t, err)
	require.Equal(t, "host", host.Type)
}
