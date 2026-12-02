package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"syscall"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"golang.org/x/sys/unix"
)

// openTestPTY returns a pseudo-terminal pair sized 80x24. The test process
// does not take it as its controlling terminal. The master is opened
// non-blocking so os.NewFile registers it with the runtime poller: Close then
// wakes a collector parked in Read and releases the descriptor at once, which
// hangs up the slave. A blocking master would leave that Read parked, and its
// close postponed, until the slave wrote again or closed.
func openTestPTY(t *testing.T) (*os.File, *os.File) {
	t.Helper()
	fd, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		t.Skip("PTY unavailable", err)
	}
	master := os.NewFile(uintptr(fd), "pty-master")
	t.Cleanup(func() { _ = master.Close() })
	if err := unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0); err != nil {
		t.Fatal(err)
	}
	number, err := unix.IoctlGetInt(fd, unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}
	slave, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", number), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = slave.Close() })
	if err := unix.IoctlSetWinsize(fd, unix.TIOCSWINSZ, &unix.Winsize{Row: 24, Col: 80}); err != nil {
		t.Fatal(err)
	}
	return master, slave
}

// newPTYScreen renders a PTY master's output at the PTY's own size. The bytes
// already passed the slave's line discipline, so they go through unchanged.
func newPTYScreen(t *testing.T, master *os.File) *lockedBuffer {
	t.Helper()
	raw, err := master.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var size *unix.Winsize
	// Control, unlike Fd, leaves the master in the runtime poller.
	if ctlErr := raw.Control(func(fd uintptr) { size, err = unix.IoctlGetWinsize(int(fd), unix.TIOCGWINSZ) }); ctlErr != nil {
		t.Fatal(ctlErr)
	}
	if err != nil {
		t.Fatal(err)
	}
	return newScreenBuffer(t, int(size.Col), int(size.Row), false)
}

// collect copies terminal output until the master is closed or hung up.
func collect(t *testing.T, master *os.File) *lockedBuffer {
	t.Helper()
	out := newPTYScreen(t, master)
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := master.Read(buf)
			_, _ = out.Write(buf[:n])
			if err != nil {
				return
			}
		}
	}()
	return out
}

// The collector drains every byte and parks in Read while the slave stays
// open; closing the master must still end it.
func TestOpenTestPTYMasterCloseStopsParkedCollector(t *testing.T) {
	master, slave := openTestPTY(t)
	// Only a descriptor registered with the runtime poller accepts deadlines,
	// and only such a descriptor lets Close wake a parked Read.
	if err := master.SetReadDeadline(time.Time{}); err != nil {
		t.Fatal("PTY master is outside the runtime poller:", err)
	}
	collected, joined := collectDiagnosisPTY(t, master)
	if _, err := slave.WriteString("drained\r\n"); err != nil {
		t.Fatal(err)
	}
	waitForOutput(t, collected, "drained")
	if err := master.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-joined:
	case <-time.After(testHangCap):
		t.Fatal("closing the master left the collector blocked in Read")
	}
}

func noFallback(t *testing.T) func() (*os.File, error) {
	return func() (*os.File, error) {
		t.Error("terminal stdin was replaced by the controlling terminal")
		return nil, errors.New("unexpected open")
	}
}

// A single "q" without a newline reaches the program only in raw mode, so the
// wrapped descriptor must still reach Bubble Tea's raw-mode setup.
func TestRunTUITerminalStdinKeepsRawModeAndDescriptor(t *testing.T) {
	master, slave := openTestPTY(t)
	before, err := unix.IoctlGetTermios(int(slave.Fd()), unix.TCGETS)
	if err != nil {
		t.Fatal(err)
	}
	out := collect(t, master)
	terminal := tuiTerminal{stdin: slave, openTTY: noFallback(t)}
	done := runSession(context.Background(), fixtureHost(), func(ctx context.Context, m tea.Model) (tea.Model, error) {
		return terminal.run(ctx, m, nil, slave)
	})
	waitForOutput(t, out, "fixture-jobs")
	if _, err := master.WriteString("q"); err != nil {
		t.Fatal(err)
	}
	if outcome := await(t, done); outcome.err != nil {
		t.Fatalf("quit returned %v", outcome.err)
	}
	after, err := unix.IoctlGetTermios(int(slave.Fd()), unix.TCGETS)
	if err != nil {
		t.Fatal(err)
	}
	if *after != *before {
		t.Fatal("terminal mode was not restored")
	}
	if _, err := slave.Write([]byte("still open\r\n")); err != nil {
		t.Fatalf("runner closed the borrowed terminal: %v", err)
	}
}

func TestRunTUITerminalHangupEndsSession(t *testing.T) {
	master, slave := openTestPTY(t)
	collect(t, master)
	host := newBlockingHost()
	terminal := tuiTerminal{stdin: slave, openTTY: noFallback(t)}
	done := runSession(context.Background(), host, func(ctx context.Context, m tea.Model) (tea.Model, error) {
		return terminal.run(ctx, m, nil, slave)
	})
	receive(t, host.started, "apps")
	if err := master.Close(); err != nil {
		t.Fatal(err)
	}
	// A hung-up terminal reads as end of file or EIO depending on timing.
	err := await(t, done).err
	cause := error(io.EOF)
	if errors.Is(err, unix.EIO) {
		cause = unix.EIO
	}
	requireIOFailure(t, err, cause)
	receive(t, host.canceled, "apps")
}

type wrappedTUITerminal struct{ *os.File }

func TestRunTUIWrappedInputKeepsRawMode(t *testing.T) {
	master, slave := openTestPTY(t)
	before, err := unix.IoctlGetTermios(int(slave.Fd()), unix.TCGETS)
	if err != nil {
		t.Fatal(err)
	}
	out := collect(t, master)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runSession(ctx, fixtureHost(), func(ctx context.Context, m tea.Model) (tea.Model, error) {
		return RunTUI(ctx, m, wrappedTUITerminal{slave}, slave)
	})
	waitForOutput(t, out, "fixture-jobs")
	during, err := unix.IoctlGetTermios(int(slave.Fd()), unix.TCGETS)
	if err != nil {
		t.Fatal(err)
	}
	cooked := during.Lflag&unix.ICANON != 0
	if _, err := master.WriteString("q"); err != nil {
		t.Fatal(err)
	}
	if cooked {
		cancel()
	}
	outcome := await(t, done)
	if cooked {
		t.Fatalf("wrapped input lost raw mode: %v", outcome.err)
	}
	if outcome.err != nil {
		t.Fatal(outcome.err)
	}
	after, err := unix.IoctlGetTermios(int(slave.Fd()), unix.TCGETS)
	if err != nil {
		t.Fatal(err)
	}
	if *after != *before {
		t.Fatal("wrapped input terminal was not restored")
	}
	if _, err := slave.WriteString("still borrowed\r\n"); err != nil {
		t.Fatal(err)
	}
}

func TestRunTUIWrappedOutputKeepsWindowSize(t *testing.T) {
	master, slave := openTestPTY(t)
	if err := unix.IoctlSetWinsize(int(slave.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Row: 30, Col: 100}); err != nil {
		t.Fatal(err)
	}
	out := collect(t, master)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runSession(ctx, fixtureHost(), func(ctx context.Context, m tea.Model) (tea.Model, error) {
		return RunTUI(ctx, m, slave, wrappedTUITerminal{slave})
	})
	waitForOutput(t, out, "fixture-jobs")
	if _, err := master.WriteString("q"); err != nil {
		t.Fatal(err)
	}
	outcome := await(t, done)
	if outcome.err != nil {
		t.Fatal(outcome.err)
	}
	model := outcome.final.(tuiModel)
	if model.width != 100 || model.height != 30 {
		t.Fatalf("wrapped output lost terminal size: %dx%d", model.width, model.height)
	}
	if _, err := slave.WriteString("still borrowed\r\n"); err != nil {
		t.Fatal(err)
	}
}
