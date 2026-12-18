package daemon

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/SkyPanel/SkyPanel/v3/internal/config"
	"github.com/SkyPanel/SkyPanel/v3/internal/servers"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestCreateServerKeepsExistingDefinitionWhenReplacementRejected(t *testing.T) {
	root := t.TempDir()
	previous := config.ServersFolder.Value()
	require.NoError(t, config.ServersFolder.Set(root, false))
	t.Cleanup(func() { _ = config.ServersFolder.Set(previous, false) })
	t.Setenv("SKYPANEL_DOCKER_ENABLED", "false")

	const id = "termux-test"
	p := servers.CreateProgram()
	p.Identifier = id
	p.Environment.Type = "host"
	existing, err := servers.Create(p)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, servers.Delete(id)) })
	sentinel := filepath.Join(root, id, "saved-data.txt")
	require.NoError(t, os.WriteFile(sentinel, []byte("keep"), 0600))
	definition := filepath.Join(root, id+".json")
	before, err := os.ReadFile(definition)
	require.NoError(t, err)

	for name, body := range map[string]string{
		"invalid JSON":     "{",
		"Docker disabled":  `{"environment":{"type":"docker"}}`,
		"unknown runtime":  `{"environment":{"type":"other"}}`,
		"unsupported OS":   `{"environment":{"type":"host"},"requirements":{"os":"not-a-real-os"}}`,
		"invalid metadata": `{"environment":{"type":"host","root":false}}`,
	} {
		t.Run(name, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/daemon/server/"+id, strings.NewReader(body))
			c.Params = gin.Params{{Key: "serverId", Value: id}}
			createServer(c)

			require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
			require.Same(t, existing, servers.GetFromCache(id))
			after, err := os.ReadFile(definition)
			require.NoError(t, err)
			require.Equal(t, before, after)
			data, err := os.ReadFile(sentinel)
			require.NoError(t, err)
			require.Equal(t, "keep", string(data))
		})
	}
}
