package browser

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

var ErrLiveRuntimeUnhealthy = errors.New("live runtime unhealthy")

const defaultX11SocketDir = "/tmp/.X11-unix"

type LiveRuntimePlan struct {
	Display        string
	VNCPort        int
	WebsockifyPort int
	NoVNCWebRoot   string
	ScreenWidth    int
	ScreenHeight   int
}

type LiveCommand struct {
	Name string
	Args []string
	Env  []string
}

type LiveRuntime struct {
	runtimeSessionID string
	Plan             LiveRuntimePlan
	processes        []*liveProcess
	mu               sync.Mutex
	stopMu           sync.Mutex
}

type liveProcess struct {
	name   string
	cmd    *exec.Cmd
	output *tailBuffer
	done   chan struct{}
	err    error
}

type tailBuffer struct {
	mu    sync.Mutex
	limit int
	buf   bytes.Buffer
}

func NewLiveRuntimePlan(sessionRoot string, screenWidth int, screenHeight int) (LiveRuntimePlan, error) {
	if screenWidth <= 0 || screenHeight <= 0 {
		return LiveRuntimePlan{}, fmt.Errorf("invalid live runtime screen size: %dx%d", screenWidth, screenHeight)
	}
	vncPort, err := freeTCPPort()
	if err != nil {
		return LiveRuntimePlan{}, err
	}
	websockifyPort, err := freeTCPPort()
	if err != nil {
		return LiveRuntimePlan{}, err
	}
	_ = sessionRoot
	return LiveRuntimePlan{
		VNCPort:        vncPort,
		WebsockifyPort: websockifyPort,
		NoVNCWebRoot:   "/usr/share/novnc",
		ScreenWidth:    screenWidth,
		ScreenHeight:   screenHeight,
	}, nil
}

func NewLiveRuntime(sessionRoot string, screenWidth int, screenHeight int) (*LiveRuntime, error) {
	plan, err := NewLiveRuntimePlan(sessionRoot, screenWidth, screenHeight)
	if err != nil {
		return nil, err
	}
	return &LiveRuntime{Plan: plan, runtimeSessionID: filepath.Base(sessionRoot)}, nil
}

func (p LiveRuntimePlan) Commands() []LiveCommand {
	return []LiveCommand{
		{
			Name: "Xvfb",
			Args: []string{"-displayfd", "3", "-screen", "0", fmt.Sprintf("%dx%dx24", p.ScreenWidth, p.ScreenHeight), "-nolisten", "tcp"},
		},
		{
			Name: "openbox",
			Env:  []string{"DISPLAY=" + p.Display},
		},
		{
			// Canceling the session can SIGKILL x11vnc before it removes its
			// MIT-SHM segments. Avoid allocating them in the shared IPC namespace.
			Name: "x11vnc",
			Args: []string{"-display", p.Display, "-noshm", "-localhost", "-forever", "-shared", "-rfbport", strconv.Itoa(p.VNCPort), "-nopw"},
		},
		{
			Name: "websockify",
			Args: []string{"--web", p.NoVNCWebRoot, strconv.Itoa(p.WebsockifyPort), "127.0.0.1:" + strconv.Itoa(p.VNCPort)},
		},
	}
}

func (r *LiveRuntime) Start(ctx context.Context) (err error) {
	if err := validateX11SocketDir(defaultX11SocketDir); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, r.Stop(context.Background()))
		}
	}()

	// Only Xvfb can atomically choose and claim an unused X display. A free
	// TCP port (or a preflight check of X lock files) cannot reserve one.
	displayReader, displayWriter, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("%w: create Xvfb display pipe: %v", ErrLiveRuntimeUnhealthy, err)
	}
	defer displayReader.Close()
	defer displayWriter.Close()
	proc, err := r.startProcess(ctx, r.Plan.Commands()[0], displayWriter)
	_ = displayWriter.Close()
	if err != nil {
		return err
	}
	r.mu.Lock()
	r.processes = append(r.processes, proc)
	r.mu.Unlock()
	display, err := readXvfbDisplay(ctx, displayReader, proc)
	if err != nil {
		return err
	}
	r.Plan.Display = display
	slog.Info("browser session lifecycle", "event", "desktop_display_allocated", "runtime_session_id", r.runtimeSessionID, "display", display)

	// Build the remaining commands only after the actual display is known.
	for _, spec := range r.Plan.Commands()[1:] {
		proc, err := r.startProcess(ctx, spec)
		if err != nil {
			return err
		}
		r.mu.Lock()
		r.processes = append(r.processes, proc)
		r.mu.Unlock()
		if err := r.waitForCommandReady(ctx, spec.Name); err != nil {
			return err
		}
	}
	return nil
}

func readXvfbDisplay(parent context.Context, reader *os.File, proc *liveProcess) (string, error) {
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	// Closing the reader also releases the read goroutine on cancellation,
	// timeout, or process exit without a complete display notification.
	defer reader.Close()
	type notification struct {
		line string
		err  error
	}
	ready := make(chan notification, 1)
	go func() {
		line, err := bufio.NewReader(io.LimitReader(reader, 64)).ReadString('\n')
		ready <- notification{line: line, err: err}
	}()
	select {
	case <-ctx.Done():
		return "", fmt.Errorf("%w: waiting for Xvfb display: %w%s", ErrLiveRuntimeUnhealthy, ctx.Err(), proc.diagnostics())
	case <-proc.done:
		return "", fmt.Errorf("%w: Xvfb exited before reporting its display: %v%s", ErrLiveRuntimeUnhealthy, proc.err, proc.diagnostics())
	case result := <-ready:
		if result.err != nil {
			return "", fmt.Errorf("%w: read Xvfb display: %w%s", ErrLiveRuntimeUnhealthy, result.err, proc.diagnostics())
		}
		number, err := strconv.Atoi(strings.TrimSuffix(result.line, "\n"))
		if err != nil || number < 0 {
			return "", fmt.Errorf("%w: invalid Xvfb display notification %q", ErrLiveRuntimeUnhealthy, result.line)
		}
		return ":" + strconv.Itoa(number), nil
	}
}

func validateX11SocketDir(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: %s must exist as a root-owned directory before starting Xvfb; prepare it with mode 1777", ErrLiveRuntimeUnhealthy, path)
		}
		return fmt.Errorf("%w: inspect %s: %v", ErrLiveRuntimeUnhealthy, path, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("%w: %s must be a root-owned directory before starting Xvfb", ErrLiveRuntimeUnhealthy, path)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return nil
	}
	if stat.Uid != 0 {
		return fmt.Errorf("%w: %s must be root-owned before starting Xvfb; prepare it with mode 1777", ErrLiveRuntimeUnhealthy, path)
	}
	if info.Mode().Perm()&0777 != 0777 || info.Mode()&os.ModeSticky == 0 {
		return fmt.Errorf("%w: %s must use mode 1777 before starting Xvfb", ErrLiveRuntimeUnhealthy, path)
	}
	return nil
}

func (r *LiveRuntime) Stop(parent context.Context) error {
	r.stopMu.Lock()
	defer r.stopMu.Unlock()
	ctx, cancel := context.WithTimeout(parent, browserCloseTimeout)
	defer cancel()

	r.mu.Lock()
	processes := append([]*liveProcess(nil), r.processes...)
	r.mu.Unlock()
	var errs []error
	var pending []*liveProcess
	for i := len(processes) - 1; i >= 0; i-- {
		proc := processes[i]
		if proc == nil || proc.cmd == nil || proc.cmd.Process == nil {
			continue
		}
		pid := proc.cmd.Process.Pid
		signal := func(sig syscall.Signal) error {
			err := syscall.Kill(-pid, sig)
			if errors.Is(err, syscall.ESRCH) {
				return nil
			}
			if err != nil {
				return fmt.Errorf("signal %s to group %d: %w", sig, pid, err)
			}
			return nil
		}
		termErr := signal(syscall.SIGTERM)
		grace, stopGrace := context.WithTimeout(ctx, 2*time.Second)
		waitErr := waitLiveProcessGroup(grace, proc)
		stopGrace()
		var killErr error
		if waitErr != nil {
			// A reaped leader does not imply that its descendants have exited.
			// Always escalate the whole group, even after our budget expired.
			killErr = signal(syscall.SIGKILL)
			waitErr = waitLiveProcessGroup(ctx, proc)
		}
		if err := errors.Join(termErr, killErr, waitErr); err != nil {
			pending = append(pending, proc)
			errs = append(errs, fmt.Errorf("stop %s: %w", proc.name, err))
			slog.Error("browser session lifecycle", "event", "desktop_process_stop_failed", "runtime_session_id", r.runtimeSessionID, "process", proc.name, "pid", pid, "error_kind", cleanupErrorKind(err))
		} else {
			slog.Info("browser session lifecycle", "event", "desktop_process_stopped", "runtime_session_id", r.runtimeSessionID, "process", proc.name, "pid", pid)
		}
	}
	r.mu.Lock()
	r.processes = pending
	r.mu.Unlock()
	return errors.Join(errs...)
}

// Success requires both our single Wait owner and the absence of the process
// group. PID 1 reaps orphaned descendants; a live or unreaped member keeps the
// group present and therefore cannot be mistaken for completed cleanup.
func waitLiveProcessGroup(ctx context.Context, proc *liveProcess) error {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-proc.done:
			var exitErr *exec.ExitError
			// ErrWaitDelay confirms the leader exited but inherited output pipes
			// did not drain. Require group disappearance below before accepting it.
			if proc.err != nil && !errors.As(proc.err, &exitErr) && !errors.Is(proc.err, exec.ErrWaitDelay) {
				return proc.err
			}
			if err := syscall.Kill(-proc.cmd.Process.Pid, 0); errors.Is(err, syscall.ESRCH) {
				return nil
			} else if err != nil && !errors.Is(err, syscall.EPERM) {
				return fmt.Errorf("check group %d exit: %w", proc.cmd.Process.Pid, err)
			}
			// EPERM also means the group still exists. In particular, Darwin
			// can report it briefly while orphaned children are being reaped.
			// Keep waiting for ESRCH; never treat lack of permission as exit.
		default:
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func (r *LiveRuntime) ProxyTarget() string {
	return "http://127.0.0.1:" + strconv.Itoa(r.Plan.WebsockifyPort)
}

func (r *LiveRuntime) Health(ctx context.Context) error {
	if err := r.processesHealthy(); err != nil {
		return err
	}
	if err := waitForTCPReady(ctx, r.Plan.VNCPort, 2*time.Second); err != nil {
		return fmt.Errorf("%w: x11vnc port %d is not ready: %v", ErrLiveRuntimeUnhealthy, r.Plan.VNCPort, err)
	}
	if err := waitForTCPReady(ctx, r.Plan.WebsockifyPort, 2*time.Second); err != nil {
		return fmt.Errorf("%w: websockify port %d is not ready: %v", ErrLiveRuntimeUnhealthy, r.Plan.WebsockifyPort, err)
	}
	return nil
}

func (r *LiveRuntime) ChromeEnv() []string {
	return []string{"DISPLAY=" + r.Plan.Display}
}

func (r *LiveRuntime) startProcess(ctx context.Context, spec LiveCommand, extraFiles ...*os.File) (*liveProcess, error) {
	cmd := exec.CommandContext(ctx, spec.Name, spec.Args...)
	cmd.ExtraFiles = extraFiles
	cmd.Env = append(cmd.Environ(), spec.Env...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 2 * time.Second
	output := &tailBuffer{limit: 32 * 1024}
	cmd.Stdout = output
	cmd.Stderr = output
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", spec.Name, err)
	}
	slog.Info("browser session lifecycle", "event", "desktop_process_started", "runtime_session_id", r.runtimeSessionID, "process", spec.Name, "pid", cmd.Process.Pid)
	proc := &liveProcess{
		name:   spec.Name,
		cmd:    cmd,
		output: output,
		done:   make(chan struct{}),
	}
	go func() {
		proc.err = cmd.Wait()
		close(proc.done)
	}()
	return proc, nil
}

func (r *LiveRuntime) waitForCommandReady(ctx context.Context, name string) error {
	switch name {
	case "openbox":
		return r.waitForProcessStable(ctx, name, 100*time.Millisecond)
	case "x11vnc":
		if err := waitForTCPReady(ctx, r.Plan.VNCPort, 5*time.Second); err != nil {
			return fmt.Errorf("%w: x11vnc did not become ready on port %d: %v%s", ErrLiveRuntimeUnhealthy, r.Plan.VNCPort, err, r.processDiagnostics())
		}
	case "websockify":
		if err := waitForTCPReady(ctx, r.Plan.WebsockifyPort, 5*time.Second); err != nil {
			return fmt.Errorf("%w: websockify did not become ready on port %d: %v%s", ErrLiveRuntimeUnhealthy, r.Plan.WebsockifyPort, err, r.processDiagnostics())
		}
	}
	if err := r.processesHealthy(); err != nil {
		return err
	}
	return nil
}

func (r *LiveRuntime) waitForProcessStable(ctx context.Context, name string, duration time.Duration) error {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return r.processesHealthy()
	}
}

func (r *LiveRuntime) processesHealthy() error {
	r.mu.Lock()
	processes := append([]*liveProcess(nil), r.processes...)
	r.mu.Unlock()
	for _, proc := range processes {
		if proc == nil {
			continue
		}
		select {
		case <-proc.done:
			return fmt.Errorf("%w: %s exited: %v%s", ErrLiveRuntimeUnhealthy, proc.name, proc.err, proc.diagnostics())
		default:
		}
	}
	return nil
}

func (r *LiveRuntime) processDiagnostics() string {
	r.mu.Lock()
	processes := append([]*liveProcess(nil), r.processes...)
	r.mu.Unlock()
	var parts []string
	for _, proc := range processes {
		if proc == nil {
			continue
		}
		if diag := proc.diagnostics(); diag != "" {
			parts = append(parts, proc.name+diag)
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return ": " + strings.Join(parts, "; ")
}

func (p *liveProcess) diagnostics() string {
	if p == nil || p.output == nil {
		return ""
	}
	out := strings.TrimSpace(p.output.String())
	if out == "" {
		return ""
	}
	return " output=" + strconv.Quote(out)
}

func waitForTCPReady(ctx context.Context, port int, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		if err := ctx.Err(); err != nil {
			return err
		}
		conn, err := net.DialTimeout("tcp", "127.0.0.1:"+strconv.Itoa(port), 100*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return nil
		}
		lastErr = err
		time.Sleep(50 * time.Millisecond)
	}
	if lastErr == nil {
		lastErr = context.DeadlineExceeded
	}
	return lastErr
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.limit <= 0 {
		b.limit = 32 * 1024
	}
	_, _ = b.buf.Write(p)
	if b.buf.Len() > b.limit {
		trim := b.buf.Len() - b.limit
		next := append([]byte(nil), b.buf.Bytes()[trim:]...)
		b.buf.Reset()
		_, _ = b.buf.Write(next)
	}
	return len(p), nil
}

func (b *tailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func freeTCPPort() (int, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port, nil
}

func sessionRootFromProfileDir(profileDir string) string {
	return filepath.Dir(profileDir)
}
