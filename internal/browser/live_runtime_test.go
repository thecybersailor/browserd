package browser

import (
	"context"
	"errors"
	"net"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestLiveRuntimeCommandsUseConfiguredScreenSize(t *testing.T) {
	plan, err := NewLiveRuntimePlan("/tmp/session", 1920, 1080)
	if err != nil {
		t.Fatalf("new live runtime plan: %v", err)
	}
	commands := plan.Commands()
	if got := commands[0].Args[4]; got != "1920x1080x24" {
		t.Fatalf("expected Xvfb to use configured screen size, got %q in %+v", got, commands[0])
	}
}

func TestLiveRuntimePlanRejectsMissingScreenSize(t *testing.T) {
	_, err := NewLiveRuntimePlan("/tmp/session", 0, 1080)
	if err == nil {
		t.Fatal("expected missing screen size to fail")
	}
	_, err = NewLiveRuntimePlan("/tmp/session", 1920, 0)
	if err == nil {
		t.Fatal("expected missing screen size to fail")
	}
}

func TestLiveRuntimePlanDefersDisplayAllocationUntilStart(t *testing.T) {
	plan, err := NewLiveRuntimePlan("/tmp/session", 1920, 1080)
	if err != nil {
		t.Fatalf("new live runtime plan: %v", err)
	}
	if plan.Display != "" {
		t.Fatalf("display must be assigned by the running Xvfb, got %q", plan.Display)
	}
	if plan.VNCPort <= 0 {
		t.Fatalf("expected vnc port, got %d", plan.VNCPort)
	}
	if plan.WebsockifyPort <= 0 {
		t.Fatalf("expected websockify port, got %d", plan.WebsockifyPort)
	}
	if plan.VNCPort == plan.WebsockifyPort {
		t.Fatalf("ports must be unique: %+v", plan)
	}
	if plan.ScreenWidth != 1920 || plan.ScreenHeight != 1080 {
		t.Fatalf("expected configured screen size, got %+v", plan)
	}
}

func TestLiveRuntimeCommandsUseSessionDisplay(t *testing.T) {
	plan := LiveRuntimePlan{
		Display:        ":99",
		VNCPort:        5901,
		WebsockifyPort: 6081,
		NoVNCWebRoot:   "/usr/share/novnc",
		ScreenWidth:    1920,
		ScreenHeight:   1080,
	}
	commands := plan.Commands()
	if len(commands) != 4 {
		t.Fatalf("expected four commands, got %+v", commands)
	}
	if commands[0].Name != "Xvfb" {
		t.Fatalf("expected Xvfb first, got %+v", commands)
	}
	if got := strings.Join(commands[0].Args, " "); !strings.HasPrefix(got, "-displayfd 3 ") || strings.Contains(got, ":99") {
		t.Fatalf("Xvfb must allocate its own display: %s", got)
	}
	if commands[2].Name != "x11vnc" {
		t.Fatalf("expected x11vnc third, got %+v", commands)
	}
	if !slices.Contains(commands[2].Args, "-noshm") {
		t.Fatalf("x11vnc must not allocate SysV shared memory: %v", commands[2].Args)
	}
	if commands[3].Name != "websockify" {
		t.Fatalf("expected websockify fourth, got %+v", commands)
	}
	if commands[2].Args[1] != ":99" {
		t.Fatalf("expected x11vnc to use display, got %+v", commands[2])
	}
}

func TestReadXvfbDisplayNotification(t *testing.T) {
	for _, tc := range []struct {
		name, notification, want string
	}{
		{"zero", "0\n", ":0"},
		{"allocated", "614\n", ":614"},
		{"negative", "-1\n", ""},
		{"malformed", "not-a-display\n", ""},
		{"empty", "\n", ""},
		{"partial", "614", ""},
		{"oversized", strings.Repeat("1", 65), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader, writer, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = reader.Close(); _ = writer.Close() })
			if _, err := writer.WriteString(tc.notification); err != nil {
				t.Fatal(err)
			}
			_ = writer.Close()
			got, err := readXvfbDisplay(context.Background(), reader, &liveProcess{done: make(chan struct{})})
			if tc.want == "" {
				if !errors.Is(err, ErrLiveRuntimeUnhealthy) {
					t.Fatalf("expected unhealthy runtime, got %q, %v", got, err)
				}
			} else if err != nil || got != tc.want {
				t.Fatalf("got %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

func TestReadXvfbDisplayCancellationAndProcessExit(t *testing.T) {
	for _, mode := range []string{"cancel", "deadline", "exit"} {
		t.Run(mode, func(t *testing.T) {
			reader, writer, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = reader.Close(); _ = writer.Close() })
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
			defer cancel()
			proc := &liveProcess{done: make(chan struct{})}
			if mode == "cancel" {
				cancel()
			} else if mode == "exit" {
				proc.err = errors.New("startup failed")
				close(proc.done)
			}
			_, err = readXvfbDisplay(ctx, reader, proc)
			if !errors.Is(err, ErrLiveRuntimeUnhealthy) {
				t.Fatalf("expected unhealthy runtime, got %v", err)
			}
			if mode == "cancel" && !errors.Is(err, context.Canceled) {
				t.Fatalf("expected cancellation, got %v", err)
			}
			if mode == "deadline" && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("expected deadline, got %v", err)
			}
			if _, err := reader.Read(make([]byte, 1)); !errors.Is(err, os.ErrClosed) {
				t.Fatalf("display pipe must close on failure, got %v", err)
			}
		})
	}
}

func TestValidateX11SocketDirRejectsNonRootOwnedDirectory(t *testing.T) {
	dir := t.TempDir()
	err := validateX11SocketDir(dir)
	if !errors.Is(err, ErrLiveRuntimeUnhealthy) {
		t.Fatalf("expected ErrLiveRuntimeUnhealthy, got %v", err)
	}
	if err == nil || !strings.Contains(err.Error(), "root-owned") {
		t.Fatalf("expected root-owned guidance, got %v", err)
	}
}

func TestLiveRuntimeHealthFailsWhenVNCIsNotListening(t *testing.T) {
	vncPort := freePortForTest(t)
	websockifyPort := freePortForTest(t)
	runtime := &LiveRuntime{
		Plan: LiveRuntimePlan{
			Display:        ":99",
			VNCPort:        vncPort,
			WebsockifyPort: websockifyPort,
			NoVNCWebRoot:   "/usr/share/novnc",
			ScreenWidth:    1920,
			ScreenHeight:   1080,
		},
	}

	err := runtime.Health(context.Background())
	if !errors.Is(err, ErrLiveRuntimeUnhealthy) {
		t.Fatalf("expected ErrLiveRuntimeUnhealthy, got %v", err)
	}
}

func TestLiveRuntimeHealthFailsWhenWebsockifyIsNotListening(t *testing.T) {
	vncListener, vncPort := listenLocalForTest(t)
	defer vncListener.Close()
	go func() {
		conn, err := vncListener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = conn.Write([]byte("RFB 003.008\n"))
	}()

	runtime := &LiveRuntime{
		Plan: LiveRuntimePlan{
			Display:        ":99",
			VNCPort:        vncPort,
			WebsockifyPort: freePortForTest(t),
			NoVNCWebRoot:   "/usr/share/novnc",
			ScreenWidth:    1920,
			ScreenHeight:   1080,
		},
	}

	err := runtime.Health(context.Background())
	if !errors.Is(err, ErrLiveRuntimeUnhealthy) {
		t.Fatalf("expected ErrLiveRuntimeUnhealthy, got %v", err)
	}
}

func listenLocalForTest(t *testing.T) (net.Listener, int) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen local: %v", err)
	}
	return listener, listener.Addr().(*net.TCPAddr).Port
}

func freePortForTest(t *testing.T) int {
	t.Helper()
	listener, port := listenLocalForTest(t)
	if err := listener.Close(); err != nil {
		t.Fatalf("close listener: %v", err)
	}
	time.Sleep(10 * time.Millisecond)
	return port
}
