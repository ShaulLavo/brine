//go:build linux

package inventory

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/localexec"
)

const MappingProbeImage = data.MappingProbeImage

// ProbeDataMapping exercises real keep-id ownership with a pinned disposable
// probe image. It never mounts app data, credentials or state; refusal never
// repairs modes or changes ownership. The caller holds the host mutation lock.
func ProbeDataMapping(ctx context.Context, runner localexec.Runner, root data.RootEvidence, runtime data.RuntimeIdentity) (e data.MappingEvidence, err error) {
	held, err := data.RetainSQLiteRoot(ctx, string(root.Root))
	if err != nil {
		return e, err
	}
	defer func() { err = errors.Join(err, held.Close()) }()
	return ProbeDataMappingHeld(ctx, runner, held, root, runtime)
}

// ProbeDataMappingHeld binds every file exchange to the caller's retained root.
func ProbeDataMappingHeld(ctx context.Context, runner localexec.Runner, held *data.SQLiteRootHandle, root data.RootEvidence, runtime data.RuntimeIdentity) (e data.MappingEvidence, err error) {
	evidence := data.MappingEvidence{Runtime: runtime, RunnerUID: uint32(os.Geteuid()), RunnerGID: uint32(os.Getegid()), Root: root.Root, Device: root.Device, Image: MappingProbeImage, ObservedAt: time.Now().UTC()} //nolint:gosec // Linux UID/GID originate as unsigned 32-bit syscall identities.
	if runner == nil || runtime.Validate() != nil || !root.Admits(root.Root, 1) || strings.ContainsAny(string(root.Root), ":\x00\r\n") {
		return evidence, data.ErrInvalid
	}
	stdoutRunner, ok := runner.(localexec.CaptureRunner)
	if !ok {
		return evidence, data.ErrInvalid
	}
	timeout, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if held.Location().Device != root.Device || held.Location().Inode != root.Inode {
		return evidence, data.ErrInvalid
	}
	probe, err := held.NewMappingProbe(timeout)
	if err != nil {
		return evidence, err
	}
	defer func() { err = errors.Join(err, probe.Close()) }()
	directory := probe.Path()
	uid := strconv.FormatUint(uint64(runtime.UID), 10)
	gid := strconv.FormatUint(uint64(runtime.GID), 10)
	// Fixed script; no request values or paths are interpolated into its source.
	script := `import os,stat; d=os.open("/data",os.O_RDONLY|os.O_DIRECTORY|os.O_NOFOLLOW); ds=os.fstat(d); assert ds.st_uid==os.getuid() and ds.st_gid==os.getgid(); assert ds.st_dev==int(os.environ["BRINE_PROBE_DEVICE"]) and ds.st_ino==int(os.environ["BRINE_PROBE_DIRECTORY"]); f=os.open("probe",os.O_RDWR|os.O_NOFOLLOW,dir_fd=d); s=os.fstat(f); assert s.st_uid==os.getuid() and s.st_gid==os.getgid(); assert stat.S_ISREG(s.st_mode) and s.st_nlink==1 and s.st_mode & 0o7777==0o600; assert s.st_dev==ds.st_dev and s.st_ino==int(os.environ["BRINE_PROBE_FILE"]); assert os.read(f,16)==b"host"; assert os.getuid()==int(os.environ["BRINE_UID"]) and os.getgid()==int(os.environ["BRINE_GID"]); os.lseek(f,0,0); assert os.write(f,b"container")==9; os.ftruncate(f,9); os.fsync(f); assert os.stat("probe",dir_fd=d,follow_symlinks=False).st_ino==s.st_ino; assert os.stat("/data",follow_symlinks=False).st_ino==ds.st_ino; os.close(f); os.close(d); print("mapped")`
	output, err := stdoutRunner.CaptureStdout(timeout, localexec.OutputLimit, "podman", "run", "--rm", "--network=none", "--pull=never", "--userns=keep-id:uid="+uid+",gid="+gid, "--user="+uid+":"+gid, "--umask=0077", "--env=BRINE_UID="+uid, "--env=BRINE_GID="+gid, "--env=BRINE_PROBE_DEVICE="+strconv.FormatUint(probe.Device(), 10), "--env=BRINE_PROBE_DIRECTORY="+strconv.FormatUint(probe.DirectoryInode(), 10), "--env=BRINE_PROBE_FILE="+strconv.FormatUint(probe.FileInode(), 10), "--volume="+directory+":/data:rw", MappingProbeImage, "python", "-c", script)
	if err != nil || output.Overflow || strings.TrimSpace(output.Stdout) != "mapped" {
		return evidence, fmt.Errorf("keep-id mapping probe refused")
	}
	if err = probe.VerifyExchange(timeout); err != nil {
		return evidence, err
	}
	evidence.KeepID = true
	evidence.PrivateModes = true
	evidence.HostReadWrite = true
	evidence.ContainerReadWrite = true
	return evidence, nil
}
