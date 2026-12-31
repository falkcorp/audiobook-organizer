// file: internal/tools/ollama_daemon.go
// guid: f2a3b4c5-d6e7-8901-fabc-901234567890

package tools

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

var ollamaLog = logger.New("ollama")

// OllamaDaemonConfig holds constructor parameters for OllamaDaemon.
type OllamaDaemonConfig struct {
	BinPath      string // absolute path to ollama binary
	PIDFile      string // e.g. /var/lib/audiobook-organizer/tools/ollama.pid
	Port         int    // default 11434
	ReadyTimeout int    // milliseconds to wait for health check; default 15000
}

// adoptTimeout is how long an Ollama found through the PID file gets to answer
// before it is replaced.
const adoptTimeout = 2 * time.Second

// stopTimeout is how long the daemon gets to exit after SIGTERM.
const stopTimeout = 10 * time.Second

// OllamaDaemon supervises an Ollama child process: start on demand, adopt
// across server restarts via PID file, stop when nobody uses it.
type OllamaDaemon struct {
	cfg OllamaDaemonConfig
	mu  sync.Mutex
	// child is the process this value started, nil when none runs; an adopted
	// one is known by its PID file only.
	child *ollamaChild
	// users counts the leases Acquire gave out and nobody released.
	users int
	// closed is set by Stop: the server is going away, so nothing starts again.
	closed bool
}

type ollamaChild struct {
	proc   *os.Process
	exited chan struct{} // closed once Wait returned
}

// NewOllamaDaemon creates an OllamaDaemon. Call Acquire to start it.
func NewOllamaDaemon(cfg OllamaDaemonConfig) *OllamaDaemon {
	if cfg.Port == 0 {
		cfg.Port = 11434
	}
	if cfg.ReadyTimeout == 0 {
		cfg.ReadyTimeout = 15000
	}
	return &OllamaDaemon{cfg: cfg}
}

// Port is the loopback port the daemon serves on.
func (d *OllamaDaemon) Port() int { return d.cfg.Port }

// Acquire makes sure Ollama answers, starting it when nothing does, and keeps
// it running until the returned release is called. The last release stops it, so
// one user can never stop a daemon another still needs. An Ollama that already
// answers and is not ours is used and never stopped.
//
// ctx bounds the wait for it to answer, not the life of the process.
func (d *OllamaDaemon) Acquire(ctx context.Context) (release func(), err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil, errors.New("ollama: the server is shutting down")
	}
	if err := d.ensure(ctx); err != nil {
		return nil, err
	}
	d.users++
	return sync.OnceFunc(func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.users--; d.users == 0 {
			d.stop(context.Background())
		}
	}), nil
}

// Stop stops the daemon whoever uses it, for good: the server is shutting down.
func (d *OllamaDaemon) Stop(ctx context.Context) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.closed = true
	d.stop(ctx)
}

// ensure returns nil once Ollama answers. d.mu is held.
func (d *OllamaDaemon) ensure(ctx context.Context) error {
	if d.Answers(ctx) {
		return nil
	}
	if pid, err := d.readPID(); err == nil && d.child == nil && d.isOurs(pid) && d.waitReady(ctx, adoptTimeout) == nil {
		ollamaLog.Info("adopted existing process %d", pid)
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Whatever is left of ours does not answer: end it, or forget its PID file.
	d.stop(ctx)

	cmd := exec.Command(d.cfg.BinPath, "serve")
	cmd.Env = append(os.Environ(), fmt.Sprintf("OLLAMA_HOST=127.0.0.1:%d", d.cfg.Port))
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("ollama: start: %w", err)
	}
	child := &ollamaChild{proc: cmd.Process, exited: make(chan struct{})}
	d.child = child
	if err := os.WriteFile(d.cfg.PIDFile, []byte(strconv.Itoa(cmd.Process.Pid)), 0o644); err != nil {
		ollamaLog.Warn("could not write PID file: %v", err)
	}
	go d.supervise(cmd, child)

	if err := d.waitReady(ctx, time.Duration(d.cfg.ReadyTimeout)*time.Millisecond); err != nil {
		d.child = nil
		_ = child.proc.Kill()
		d.removePIDFile()
		return err
	}
	return nil
}

// stop sends SIGTERM to our Ollama process, started or adopted, and kills it
// when it has not exited by stopTimeout or the end of ctx. d.mu is held.
func (d *OllamaDaemon) stop(ctx context.Context) {
	child := d.child
	d.child = nil
	if child == nil {
		pid, err := d.readPID()
		if err != nil {
			return
		}
		if !d.isOurs(pid) {
			ollamaLog.Info("stale PID file names process %d, removing it", pid)
			d.removePIDFile()
			return
		}
		proc, err := os.FindProcess(pid)
		if err != nil {
			d.removePIDFile()
			return
		}
		child = &ollamaChild{proc: proc, exited: make(chan struct{})}
		go func() {
			// Not our child, so there is nothing to Wait on.
			for deadline := time.Now().Add(2 * stopTimeout); processAlive(pid) && time.Now().Before(deadline); {
				time.Sleep(100 * time.Millisecond)
			}
			close(child.exited)
		}()
	}
	defer d.removePIDFile()
	if err := child.proc.Signal(syscall.SIGTERM); err != nil {
		return // already gone
	}
	select {
	case <-child.exited:
	case <-time.After(stopTimeout):
		_ = child.proc.Kill()
	case <-ctx.Done():
		_ = child.proc.Kill()
	}
	ollamaLog.Info("stopped")
}

func (d *OllamaDaemon) supervise(cmd *exec.Cmd, child *ollamaChild) {
	err := cmd.Wait()
	close(child.exited)
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.child != child {
		return // stopped on purpose, or replaced
	}
	ollamaLog.Warn("process exited unexpectedly, the next user starts it again: %v", err)
	d.child = nil
	d.removePIDFile()
}

func (d *OllamaDaemon) removePIDFile() {
	if err := os.Remove(d.cfg.PIDFile); err != nil && !errors.Is(err, os.ErrNotExist) {
		ollamaLog.Warn("could not remove PID file: %v", err)
	}
}

// Answers reports whether an Ollama serves the port now.
func (d *OllamaDaemon) Answers(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/api/tags", d.cfg.Port), nil)
	if err != nil {
		return false
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func (d *OllamaDaemon) waitReady(ctx context.Context, timeout time.Duration) error {
	for deadline := time.Now().Add(timeout); time.Now().Before(deadline); {
		if d.Answers(ctx) {
			ollamaLog.Info("ready on port %d", d.cfg.Port)
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
	return errors.New("ollama: health check timed out")
}

func (d *OllamaDaemon) readPID() (int, error) {
	b, err := os.ReadFile(d.cfg.PIDFile)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(strings.TrimSpace(string(b)))
}

// isOurs reports whether pid is a live process running our binary. After a
// reboot the PID in the file can be anybody's, and that one must not be stopped.
func (d *OllamaDaemon) isOurs(pid int) bool {
	if pid <= 1 || !processAlive(pid) {
		return false
	}
	cmdline, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil { // no procfs: macOS
		cmdline, err = exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "command=").Output()
	}
	return err == nil && strings.Contains(string(cmdline), filepath.Base(d.cfg.BinPath))
}

func processAlive(pid int) bool {
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	return proc.Signal(syscall.Signal(0)) == nil
}
