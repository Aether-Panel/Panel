//go:build linux && !android

package servers

import (
	"bytes"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/SkyPanel/SkyPanel/v3/pkg/skypanel"
	"github.com/stretchr/testify/require"
)

func TestHostRuntimePTYLifecyclePreservesWorkspace(t *testing.T) {
	t.Setenv("SKYPANEL_DOCKER_ENABLED", "false")
	t.Setenv("SKYPANEL_SECURITY_DISABLEUNSHARE", "true")
	root := t.TempDir()
	server := skypanel.Server{Identifier: "host-pty"}
	env, err := CreateEnvironment("host", root, root, server)
	require.NoError(t, err)
	work := filepath.Join(root, server.Identifier)
	require.NoError(t, os.Mkdir(work, 0700))
	saved := filepath.Join(work, "data.txt")
	require.NoError(t, os.WriteFile(saved, []byte("keep"), 0600))

	require.Error(t, env.ExecuteAsync(skypanel.ExecutionData{}))
	idle := make(chan struct{})
	go func() {
		_ = env.WaitForMainProcess()
		close(idle)
	}()
	select {
	case <-idle:
	case <-time.After(time.Second):
		t.Fatal("invalid start left its lifecycle waiter pending")
	}

	require.NoError(t, env.ExecuteAsync(skypanel.ExecutionData{Command: "/bin/cat"}))
	t.Cleanup(func() { _ = env.Kill(); _ = env.WaitForMainProcessFor(time.Second) })
	_, err = env.Console.Write([]byte("host runtime smoke\n"))
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		console, _ := env.GetConsole()
		return bytes.Contains(console, []byte("host runtime smoke"))
	}, 5*time.Second, 20*time.Millisecond)

	stats, err := env.GetStats()
	require.NoError(t, err)
	require.True(t, stats.Running)
	require.NoError(t, env.SendCode(int(syscall.SIGTERM)))
	require.NoError(t, env.WaitForMainProcessFor(5*time.Second))
	running, err := env.IsRunning()
	require.NoError(t, err)
	require.False(t, running)
	data, err := os.ReadFile(saved)
	require.NoError(t, err)
	require.Equal(t, "keep", string(data))
}
