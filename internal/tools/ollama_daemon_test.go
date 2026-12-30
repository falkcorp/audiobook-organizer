// file: internal/tools/ollama_daemon_test.go
// guid: e1f2a3b4-c5d6-7890-efab-890123456789

package tools_test

import (
	"context"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/tools"
)

// TestMain lets the test binary stand in for Ollama: "<binary> serve" answers
// the health check on OLLAMA_HOST until it is stopped.
func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == "serve" {
		if os.Getenv("OLLAMA_TEST_BROKEN") != "" {
			os.Exit(1)
		}
		_ = http.ListenAndServe(os.Getenv("OLLAMA_HOST"), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		os.Exit(1)
	}
	os.Exit(m.Run())
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func newDaemon(t *testing.T, port int, pidFile string) *tools.OllamaDaemon {
	t.Helper()
	bin, err := os.Executable()
	require.NoError(t, err)
	d := tools.NewOllamaDaemon(tools.OllamaDaemonConfig{BinPath: bin, PIDFile: pidFile, Port: port, ReadyTimeout: 10000})
	t.Cleanup(func() { d.Stop(context.Background()) })
	return d
}

func readPID(t *testing.T, pidFile string) int {
	t.Helper()
	b, err := os.ReadFile(pidFile)
	require.NoError(t, err)
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	require.NoError(t, err)
	return pid
}

// The daemon outlives the context it was started with and the first of two
// users, and stops with the last.
func TestOllamaDaemon_RunsUntilTheLastRelease(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "ollama.pid")
	d := newDaemon(t, freePort(t), pidFile)
	ctx, cancel := context.WithCancel(t.Context())
	first, err := d.Acquire(ctx)
	require.NoError(t, err)
	cancel()
	pid := readPID(t, pidFile)
	second, err := d.Acquire(t.Context())
	require.NoError(t, err)
	require.Equal(t, pid, readPID(t, pidFile), "a second user started a second process")

	first()
	first() // releasing twice counts once
	require.True(t, d.Answers(t.Context()), "stopped under a user that still needs it")
	second()
	require.False(t, d.Answers(t.Context()))
	require.NoFileExists(t, pidFile)

	third, err := d.Acquire(t.Context())
	require.NoError(t, err, "it does not start again after a stop")
	third()
}

// A crashed daemon is started again by the next user.
func TestOllamaDaemon_RestartsAfterACrash(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "ollama.pid")
	d := newDaemon(t, freePort(t), pidFile)
	release, err := d.Acquire(t.Context())
	require.NoError(t, err)
	defer release()
	proc, err := os.FindProcess(readPID(t, pidFile))
	require.NoError(t, err)
	require.NoError(t, proc.Kill())
	require.Eventually(t, func() bool { return !d.Answers(t.Context()) }, 5*time.Second, 10*time.Millisecond)
	again, err := d.Acquire(t.Context())
	require.NoError(t, err)
	again()
	require.True(t, d.Answers(t.Context()))
}

// A new server adopts the daemon an earlier one left, and stops it.
func TestOllamaDaemon_AdoptsAndStops(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "ollama.pid")
	port := freePort(t)
	_, err := newDaemon(t, port, pidFile).Acquire(t.Context())
	require.NoError(t, err)
	pid := readPID(t, pidFile)

	next := newDaemon(t, port, pidFile)
	release, err := next.Acquire(t.Context())
	require.NoError(t, err)
	require.Equal(t, pid, readPID(t, pidFile))
	release()
	require.False(t, next.Answers(t.Context()))
	require.NoFileExists(t, pidFile)
}

// A PID file naming somebody else's process is dropped, and that process is
// left alone, whether or not something answers on the port.
func TestOllamaDaemon_NeverStopsAStranger(t *testing.T) {
	stranger := exec.Command("sleep", "60")
	require.NoError(t, stranger.Start())
	exited := make(chan struct{})
	go func() { _ = stranger.Wait(); close(exited) }()
	t.Cleanup(func() { _ = stranger.Process.Kill(); <-exited })

	for _, external := range []bool{false, true} {
		pidFile := filepath.Join(t.TempDir(), "ollama.pid")
		require.NoError(t, os.WriteFile(pidFile, []byte(strconv.Itoa(stranger.Process.Pid)), 0o600))
		port := freePort(t)
		if external {
			l, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
			require.NoError(t, err)
			srv := &http.Server{Handler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})}
			go func() { _ = srv.Serve(l) }()
			t.Cleanup(func() { _ = srv.Close() })
		}
		d := newDaemon(t, port, pidFile)
		release, err := d.Acquire(t.Context())
		require.NoError(t, err)
		release()
		require.Equal(t, external, d.Answers(t.Context()), "an Ollama that is not ours was stopped, or ours was not")
		require.NoFileExists(t, pidFile)
	}
	select {
	case <-exited:
		t.Fatal("the process the stale PID file named was stopped")
	case <-time.After(100 * time.Millisecond):
	}
}

func TestOllamaDaemon_FailedStartLeavesNothing(t *testing.T) {
	t.Setenv("OLLAMA_TEST_BROKEN", "1")
	pidFile := filepath.Join(t.TempDir(), "ollama.pid")
	require.NoError(t, os.WriteFile(pidFile, []byte("99999999"), 0o600))
	bin, err := os.Executable()
	require.NoError(t, err)
	d := tools.NewOllamaDaemon(tools.OllamaDaemonConfig{BinPath: bin, PIDFile: pidFile, Port: freePort(t), ReadyTimeout: 500})
	_, err = d.Acquire(t.Context())
	require.Error(t, err)
	require.NoFileExists(t, pidFile)
}

// Stop is the server's shutdown: it ends the daemon under its users, and
// nothing starts it again.
func TestOllamaDaemon_StopIsFinal(t *testing.T) {
	d := newDaemon(t, freePort(t), filepath.Join(t.TempDir(), "ollama.pid"))
	release, err := d.Acquire(t.Context())
	require.NoError(t, err)
	d.Stop(t.Context())
	require.False(t, d.Answers(t.Context()))
	release()
	_, err = d.Acquire(t.Context())
	require.Error(t, err)
}
