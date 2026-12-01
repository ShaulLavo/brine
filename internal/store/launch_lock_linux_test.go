//go:build linux

package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/ops"
	"golang.org/x/sys/unix"
)

func TestHostAndLaunchLocksCloseOnExec(t *testing.T) {
	s := openTest(t)
	for _, readOnly := range []bool{false, true} {
		for _, name := range []string{"host", "launch"} {
			t.Run(name+"/readOnly="+strconv.FormatBool(readOnly), func(t *testing.T) {
				view := &Store{dir: s.dir, readOnly: readOnly}
				acquire := view.AcquireHostLock
				if name == "launch" {
					acquire = view.AcquireLaunchLock
				}
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				lock, err := acquire(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer func() {
					if err := lock.Release(); err != nil {
						t.Error(err)
					}
				}()
				flags, err := unix.FcntlInt(lock.(*hostLock).file.Fd(), unix.F_GETFD, 0)
				if err != nil || flags&unix.FD_CLOEXEC == 0 {
					t.Fatalf("lock can survive exec: flags=%#x error=%v", flags, err)
				}
			})
		}
	}
}

func TestLaunchLockSecurityExclusionAndIndependence(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	launch, err := s.AcquireLaunchLock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer launch.Release()
	info, err := os.Stat(filepath.Join(s.dir, "launch.lock"))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("private lock mode: %v %v", info, err)
	}
	host, err := s.AcquireHostLock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer host.Release()
	wait, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	if _, err := s.AcquireLaunchLock(wait); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("launch exclusion: %v", err)
	}
	launch.Release()
	reacquired, err := s.AcquireLaunchLock(ctx)
	if err != nil {
		t.Fatalf("host lock blocks independent launch: %v", err)
	}
	reacquired.Release()
}

func TestLaunchLockRejectsUnsafeFiles(t *testing.T) {
	for _, kind := range []string{"symlink", "directory"} {
		t.Run(kind, func(t *testing.T) {
			s := openTest(t)
			path := filepath.Join(s.dir, "launch.lock")
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			var err error
			if kind == "symlink" {
				err = os.Symlink(filepath.Join(s.dir, "control.db"), path)
			} else {
				err = os.Mkdir(path, 0700)
			}
			if err != nil {
				t.Fatal(err)
			}
			if lock, err := s.AcquireLaunchLock(context.Background()); err == nil {
				lock.Release()
				t.Fatal("unsafe lock accepted")
			}
		})
	}
}

func TestLaunchLockExclusionAndSIGKILLRecovery(t *testing.T) {
	dir := stateDir(t)
	if err := Initialize(t.Context(), dir); err != nil {
		t.Fatal(err)
	}
	cmd := startHelper(t, dir, "", "launch-lock")
	s, err := OpenReadWrite(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	wait, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	_, err = s.AcquireLaunchLock(wait)
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("live child did not exclude launcher: %v", err)
	}
	killHelper(t, cmd)
	wait, cancel = context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	lock, err := s.AcquireLaunchLock(wait)
	if err != nil {
		t.Fatalf("SIGKILL left launch lock held: %v", err)
	}
	lock.Release()
}

func TestTryHostLockDoesNotWaitAndCanBeReacquired(t *testing.T) {
	s := openTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	host, err := s.TryAcquireHostLock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer host.Release()
	if lock, err := s.TryAcquireHostLock(ctx); !errors.Is(err, ops.ErrLockUnavailable) || lock != nil || ctx.Err() != nil {
		t.Fatalf("try-lock waited or acquired a contended lock: %v %v", lock, err)
	}
	if err := host.Release(); err != nil {
		t.Fatal(err)
	}
	host, err = s.TryAcquireHostLock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer host.Release()
	cancel()
	if lock, err := s.TryAcquireHostLock(ctx); !errors.Is(err, context.Canceled) || lock != nil {
		t.Fatalf("canceled try-lock acquired: %v %v", lock, err)
	}
}
