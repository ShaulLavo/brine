//go:build linux

package dropartifact

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/result"
	"golang.org/x/sys/unix"
)

func TestDestinationWriteFailureRetainsFilesystemClassification(t *testing.T) {
	if os.Getenv("BRINE_ARTIFACT_WRITE_ERROR_CHILD") == "1" {
		checkDestinationWriteLimit(t)
		return
	}
	executable, err := os.Executable()
	must(t, err)
	command := exec.CommandContext(t.Context(), executable, "-test.run=^TestDestinationWriteFailureRetainsFilesystemClassification$")
	command.Env = append(os.Environ(), "BRINE_ARTIFACT_WRITE_ERROR_CHILD=1")
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("isolated write-failure control: %v\n%s", err, output)
	}
}

func checkDestinationWriteLimit(t *testing.T) {
	var before unix.Rlimit
	must(t, unix.Getrlimit(unix.RLIMIT_FSIZE, &before))
	must(t, unix.Setrlimit(unix.RLIMIT_FSIZE, &unix.Rlimit{Cur: 4096, Max: before.Max}))
	t.Cleanup(func() { must(t, unix.Setrlimit(unix.RLIMIT_FSIZE, &before)) })
	root, name := staging(t)
	raw := bytes.Repeat([]byte("x"), 8192)
	_, err := Extract(t.Context(), bytes.NewReader(raw), int64(len(raw)), SingleFile, "index.html", root, Limits{})
	var failure *Error
	if !errors.As(err, &failure) || failure.Field != "artifact.destination" || result.Classify(err).Code() != result.RecoveryRequired {
		t.Fatalf("destination write classified as invalid input: %v", err)
	}
	info, err := os.Stat(filepath.Join(name, "index.html"))
	must(t, err)
	if info.Size() == 0 || info.Size() > 4096 {
		t.Fatal("file-size control did not preserve bounded partial output", info.Size())
	}
}

type directoryCancellation struct {
	*bytes.Reader
	payload int64
	armed   bool
}

func (r *directoryCancellation) ReadAt(p []byte, offset int64) (int, error) {
	if offset == r.Size() {
		r.armed = true
	}
	if r.armed && offset == r.payload {
		return 0, context.Canceled
	}
	return r.Reader.ReadAt(p, offset)
}

func TestZIPDirectoryReadPreservesCancellation(t *testing.T) {
	raw := zipBytes(t, []fixtureEntry{{"dir/", "", fs.ModeDir | 0700}})
	reader, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	must(t, err)
	offset, err := reader.File[0].DataOffset()
	must(t, err)
	source := &directoryCancellation{Reader: bytes.NewReader(raw), payload: offset}
	root, _ := staging(t)
	_, err = Extract(t.Context(), source, int64(len(raw)), Zip, "", root, Limits{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("directory cancellation converted to a format refusal: %v", err)
	}
}

type extentReadCounter struct {
	*bytes.Reader
	bytes int
	calls int
}

func (r *extentReadCounter) ReadAt(p []byte, offset int64) (int, error) {
	r.calls++
	n, err := r.Reader.ReadAt(p, offset)
	r.bytes += n
	return n, err
}

func TestInputExtentUsesBoundaryProbes(t *testing.T) {
	for _, size := range []int{0, 1, 8192} {
		source := &extentReadCounter{Reader: bytes.NewReader(make([]byte, size))}
		must(t, verifyInput(t.Context(), source, int64(size)))
		if source.bytes > 1 || source.calls > 2 {
			t.Fatalf("extent verification read the contents: size=%d bytes=%d calls=%d", size, source.bytes, source.calls)
		}
	}
}

func TestCommonTarMetadataAndRootPrefix(t *testing.T) {
	headers := []*tar.Header{
		{Name: "./", Typeflag: tar.TypeDir, Mode: 0700},
		{Name: "./index.html", Size: 4, Mode: 0600, Format: tar.FormatPAX, PAXRecords: map[string]string{
			"SCHILY.xattr.user.fixture":     "value",
			"LIBARCHIVE.xattr.user.fixture": "dmFsdWU=",
			"LIBARCHIVE.creationtime":       "1.0",
		}},
	}
	raw := tarBytes(t, headers, []string{"", "home"})
	tree, _, err := runExtract(t, raw, Tar, "", Limits{})
	must(t, err)
	expected, _, err := runExtract(t, []byte("home"), SingleFile, "index.html", Limits{})
	must(t, err)
	if tree.Digest != expected.Digest || !tree.Index || tree.Directories != 0 {
		t.Fatalf("tool metadata changed the content tree: %+v", tree)
	}
}

func TestBatchDurabilityOrdersConstructionAndSealing(t *testing.T) {
	root, name := staging(t)
	destination, err := openDestination(root)
	must(t, err)
	t.Cleanup(func() { must(t, destination.Close()) })
	s := newReviewExtraction(t, destination)
	must(t, s.file("assets/index.html", 4, strings.NewReader("home")))
	calls := 0
	destination.flush = func(fd int) error {
		calls++
		checkDurabilityModes(t, name, calls)
		return unix.Syncfs(fd)
	}
	must(t, s.seal())
	if calls != 2 {
		t.Fatal("construction and sealing must each be flushed once", calls)
	}
}

func newReviewExtraction(t *testing.T, destination *destination) *extraction {
	t.Helper()
	bounds, err := normalize(Limits{})
	must(t, err)
	return &extraction{ctx: t.Context(), root: destination, bounds: bounds, dirs: map[string]bool{"": true}, members: make(map[string]bool), declared: make(map[string]bool)}
}

func checkDurabilityModes(t *testing.T, root string, phase int) {
	t.Helper()
	for _, name := range []string{".", "assets", "assets/index.html"} {
		checkDurabilityMode(t, filepath.Join(root, name), phase)
	}
}

func checkDurabilityMode(t *testing.T, name string, phase int) {
	t.Helper()
	info, err := os.Stat(name)
	must(t, err)
	want := fs.FileMode(0600)
	if info.IsDir() {
		want = 0700
	}
	if phase == 2 {
		want = 0444
		if info.IsDir() {
			want = 0555
		}
	}
	if info.Mode().Perm() != want {
		t.Fatalf("phase %d mode %s: %v, want %v", phase, name, info.Mode().Perm(), want)
	}
}

func TestBatchDurabilityFailureNeverReportsSuccess(t *testing.T) {
	for _, failAt := range []int{1, 2} {
		t.Run(fmt.Sprint(failAt), func(t *testing.T) { checkFlushFailure(t, failAt) })
	}
}

func checkFlushFailure(t *testing.T, failAt int) {
	root, name := staging(t)
	destination, err := openDestination(root)
	must(t, err)
	t.Cleanup(func() { must(t, destination.Close()) })
	s := newReviewExtraction(t, destination)
	must(t, s.file("assets/index.html", 4, strings.NewReader("home")))
	calls := 0
	destination.flush = func(int) error {
		calls++
		if calls == failAt {
			return unix.EIO
		}
		return nil
	}
	err = s.seal()
	expectRefusal(t, err, "artifact.destination")
	if result.Classify(err).Code() != result.RecoveryRequired || calls != failAt {
		t.Fatal("failed flush was not a recovery-required stop", calls, err)
	}
	checkDurabilityModes(t, name, failAt)
}

type cancellationAtCheck struct {
	context.Context
	calls, failAt int
}

func (c *cancellationAtCheck) Err() error {
	c.calls++
	if c.calls > c.failAt {
		return context.Canceled
	}
	return nil
}

func TestCancellationAtEveryInputAndSealCheck(t *testing.T) {
	entries := []fixtureEntry{{"index.html", "home", 0}, {"assets/app.js", strings.Repeat("a", 5000), 0}}
	for _, format := range []Format{SingleFile, Tar, TarGzip, Zip} {
		t.Run(string(format), func(t *testing.T) { checkCancellationPoints(t, format, entries) })
	}
	t.Run("ZIP directory", func(t *testing.T) {
		checkCancellationPoints(t, Zip, []fixtureEntry{{"dir/", "", fs.ModeDir | 0700}, {"dir/a", "x", 0}})
	})
}

func checkCancellationPoints(t *testing.T, format Format, entries []fixtureEntry) {
	t.Helper()
	raw := archiveBytes(t, format, entries)
	ctx := &cancellationAtCheck{Context: t.Context(), failAt: 1 << 30}
	root, _ := staging(t)
	_, err := Extract(ctx, bytes.NewReader(raw), int64(len(raw)), format, "index.html", root, Limits{})
	must(t, err)
	for k := range ctx.calls {
		checkCancelledExtraction(t, raw, format, k)
	}
}

func checkCancelledExtraction(t *testing.T, raw []byte, format Format, failAt int) {
	t.Helper()
	root, _ := staging(t)
	ctx := &cancellationAtCheck{Context: t.Context(), failAt: failAt}
	_, err := Extract(ctx, bytes.NewReader(raw), int64(len(raw)), format, "index.html", root, Limits{})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("cancellation at check %d returned %v", failAt, err)
	}
}

func TestTenThousandFileTree(t *testing.T) {
	entries := make([]fixtureEntry, 10000)
	for i := range entries {
		entries[i] = fixtureEntry{name: fmt.Sprintf("f%05d", i)}
	}
	raw := zipBytes(t, entries)
	start := time.Now()
	tree, _, err := runExtract(t, raw, Zip, "", Limits{})
	must(t, err)
	if len(tree.Files) != 10000 {
		t.Fatal("missing tree members", len(tree.Files))
	}
	t.Logf("10,000-file extraction completed in %s", time.Since(start))
}

type shortDestinationWriter struct{}

func (shortDestinationWriter) Write(p []byte) (int, error) { return len(p) - 1, nil }

func TestDestinationShortWriteIsRecorded(t *testing.T) {
	writer := &destinationWriter{Writer: shortDestinationWriter{}}
	_, err := writer.Write([]byte("x"))
	if !errors.Is(err, io.ErrShortWrite) || !errors.Is(writer.err, io.ErrShortWrite) {
		t.Fatal("destination short write was not retained", err, writer.err)
	}
}
