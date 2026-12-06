//go:build linux

package hostupgrade

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	replacedPoll     = 25 * time.Millisecond
	replacedGrace    = 2 * time.Second
	minReplacedGrace = 100 * time.Millisecond
)

type replacedTarget struct {
	wantDeleted     string
	dev             uint64
	ino             uint64
	runnerUID       int
	selfPID         int
	selfUserNS      string
	strictExeAccess bool
}

// drainReplacedProcesses stops every runner-owned host process still executing
// a replaced binary at binaryPath before admission reopens. It fails closed if
// /proc cannot be inspected or any matching process remains when ctx ends.
// When strictExeAccess is true (as in production under root), an unreadable
// /proc/<pid>/exe on a runner-owned process also fails closed.
func drainReplacedProcesses(ctx context.Context, procRoot, binaryPath string, runnerUID int, strictExeAccess bool) error {
	target, err := newReplacedTarget(procRoot, binaryPath, runnerUID, strictExeAccess)
	if err != nil {
		return err
	}
	grace := replacedGraceFor(ctx)
	seen := map[int]time.Time{}
	ticker := time.NewTicker(replacedPoll)
	defer ticker.Stop()
	for {
		pids, err := findReplacedProcesses(procRoot, target)
		if err != nil {
			return err
		}
		if len(pids) == 0 {
			return nil
		}
		if err := signalReplaced(procRoot, pids, target, seen, grace); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return remainingReplacedError(procRoot, target, ctx.Err())
		case <-ticker.C:
		}
	}
}

func newReplacedTarget(procRoot, binaryPath string, runnerUID int, strictExeAccess bool) (replacedTarget, error) {
	resolved, err := filepath.EvalSymlinks(binaryPath)
	if err != nil {
		return replacedTarget{}, err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return replacedTarget{}, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.Mode().IsRegular() {
		return replacedTarget{}, errors.New("installed binary is not a regular file")
	}
	selfUserNS, err := readUserNS(filepath.Join(procRoot, "self"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return replacedTarget{}, err
	}
	return replacedTarget{
		wantDeleted:     resolved + " (deleted)",
		dev:             uint64(st.Dev),
		ino:             uint64(st.Ino),
		runnerUID:       runnerUID,
		selfPID:         os.Getpid(),
		selfUserNS:      selfUserNS,
		strictExeAccess: strictExeAccess,
	}, nil
}

func replacedGraceFor(ctx context.Context) time.Duration {
	deadline, ok := ctx.Deadline()
	if !ok {
		return replacedGrace
	}
	remaining := time.Until(deadline)
	if remaining >= 2*replacedGrace {
		return replacedGrace
	}
	grace := remaining / 2
	if grace < minReplacedGrace {
		return minReplacedGrace
	}
	return grace
}

func findReplacedProcesses(procRoot string, target replacedTarget) ([]int, error) {
	entries, err := os.ReadDir(procRoot)
	if err != nil {
		return nil, err
	}
	var matches []int
	for _, entry := range entries {
		pid, ok := parsePID(entry.Name())
		if !ok || pid == target.selfPID {
			continue
		}
		matched, err := inspectProcess(procRoot, pid, target)
		if err != nil {
			return nil, err
		}
		if matched {
			matches = append(matches, pid)
		}
	}
	return matches, nil
}

func parsePID(name string) (int, bool) {
	if name == "" || name[0] < '1' || name[0] > '9' {
		return 0, false
	}
	pid, err := strconv.Atoi(name)
	if err != nil || pid <= 0 {
		return 0, false
	}
	return pid, true
}

func inspectProcess(procRoot string, pid int, target replacedTarget) (bool, error) {
	pidDir := filepath.Join(procRoot, strconv.Itoa(pid))
	exePath := filepath.Join(pidDir, "exe")
	link, err := os.Readlink(exePath)
	if err != nil {
		return handleExeReadlinkError(pidDir, pid, target, err)
	}
	if link != target.wantDeleted {
		return false, nil
	}
	owned, alive, err := processOwnedBy(pidDir, target.runnerUID)
	if err != nil || !alive || !owned {
		return false, err
	}
	sameNS, err := sameUserNamespace(pidDir, target.selfUserNS)
	if err != nil || !sameNS {
		return false, err
	}
	return exeMatchesReplaced(exePath, target)
}

func handleExeReadlinkError(pidDir string, pid int, target replacedTarget, readErr error) (bool, error) {
	if isProcessGone(readErr) {
		return false, nil
	}
	owned, alive, uidErr := processOwnedBy(pidDir, target.runnerUID)
	if uidErr != nil {
		return false, errors.Join(readErr, uidErr)
	}
	if !alive || !owned {
		return false, nil
	}
	if !target.strictExeAccess && errors.Is(readErr, os.ErrPermission) {
		return false, nil
	}
	return false, fmt.Errorf("inspect exe for runner pid %d: %w", pid, readErr)
}

func exeMatchesReplaced(exePath string, target replacedTarget) (bool, error) {
	info, err := os.Stat(exePath)
	if isProcessGone(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return false, errors.New("unsupported stat info for process executable")
	}
	return uint64(st.Dev) == target.dev && uint64(st.Ino) != target.ino, nil
}

func sameUserNamespace(pidDir, selfUserNS string) (bool, error) {
	if selfUserNS == "" {
		return true, nil
	}
	ns, err := readUserNS(pidDir)
	if isProcessGone(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return ns == selfUserNS, nil
}

func readUserNS(pidDir string) (string, error) {
	return os.Readlink(filepath.Join(pidDir, "ns", "user"))
}

func processOwnedBy(pidDir string, runnerUID int) (owned, alive bool, err error) {
	// #nosec G304 -- Reads Linux /proc/<pid>/status for numeric PIDs under procRoot.
	raw, err := os.ReadFile(filepath.Join(pidDir, "status"))
	if isProcessGone(err) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	return parseProcStatus(string(raw), runnerUID)
}

func parseProcStatus(status string, runnerUID int) (owned, alive bool, err error) {
	stateLine, uidLine := procStatusLines(status)
	if stateLine == "" || uidLine == "" {
		return false, false, errors.New("incomplete proc status")
	}
	state := strings.Fields(stateLine)
	alive = len(state) > 0 && state[0] != "Z" && state[0] != "X"
	owned, err = statusUIDMatches(uidLine, runnerUID)
	return owned, alive, err
}

func procStatusLines(status string) (stateLine, uidLine string) {
	for line := range strings.SplitSeq(status, "\n") {
		if rest, ok := strings.CutPrefix(line, "State:"); ok {
			stateLine = rest
			continue
		}
		if rest, ok := strings.CutPrefix(line, "Uid:"); ok {
			uidLine = rest
		}
	}
	return stateLine, uidLine
}

func statusUIDMatches(raw string, runnerUID int) (bool, error) {
	fields := strings.Fields(raw)
	if len(fields) < 2 {
		return false, errors.New("malformed proc status Uid line")
	}
	realUID, err := strconv.Atoi(fields[0])
	if err != nil {
		return false, err
	}
	effUID, err := strconv.Atoi(fields[1])
	if err != nil {
		return false, err
	}
	return realUID == runnerUID || effUID == runnerUID, nil
}

func isProcessGone(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH)
}

func signalReplaced(procRoot string, pids []int, target replacedTarget, seen map[int]time.Time, grace time.Duration) error {
	now := time.Now()
	for _, pid := range pids {
		sig := signalForPID(pid, seen, now, grace)
		if sig == 0 {
			continue
		}
		if err := signalVerifiedProcess(procRoot, pid, target, sig); err != nil {
			return err
		}
	}
	return nil
}

func signalForPID(pid int, seen map[int]time.Time, now time.Time, grace time.Duration) syscall.Signal {
	first, existed := seen[pid]
	if !existed {
		seen[pid] = now
		return syscall.SIGTERM
	}
	if now.Sub(first) >= grace {
		return syscall.SIGKILL
	}
	return 0
}

func signalVerifiedProcess(procRoot string, pid int, target replacedTarget, sig syscall.Signal) error {
	pidfd, err := unix.PidfdOpen(pid, 0)
	if errors.Is(err, unix.ESRCH) {
		return nil
	}
	if errors.Is(err, unix.ENOSYS) {
		return killVerifiedFallback(procRoot, pid, target, sig)
	}
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(pidfd) }()
	matched, err := inspectProcess(procRoot, pid, target)
	if err != nil || !matched {
		return err
	}
	if err := unix.PidfdSendSignal(pidfd, sig, nil, 0); err != nil && !errors.Is(err, unix.ESRCH) {
		return err
	}
	return nil
}

func killVerifiedFallback(procRoot string, pid int, target replacedTarget, sig syscall.Signal) error {
	matched, err := inspectProcess(procRoot, pid, target)
	if err != nil || !matched {
		return err
	}
	if err := syscall.Kill(pid, sig); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	return nil
}

func remainingReplacedError(procRoot string, target replacedTarget, cause error) error {
	pids, err := findReplacedProcesses(procRoot, target)
	if err != nil {
		return errors.Join(cause, err)
	}
	if len(pids) == 0 {
		return nil
	}
	return fmt.Errorf("stale processes still executing replaced binary %v: %w", pids, cause)
}
