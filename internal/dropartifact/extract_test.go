//go:build linux

package dropartifact

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"github.com/ShaulLavo/brine/internal/result"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func tarBytes(t testing.TB, headers []*tar.Header, bodies []string) []byte {
	t.Helper()
	var b bytes.Buffer
	w := tar.NewWriter(&b)
	for i, h := range headers {
		must(t, w.WriteHeader(h))
		_, err := w.Write([]byte(bodies[i]))
		must(t, err)
	}
	must(t, w.Close())
	return b.Bytes()
}
func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func staging(t testing.TB) (*os.Root, string) {
	t.Helper()
	p := t.TempDir()
	must(t, os.Chmod(p, 0700)) // #nosec G302 -- Private directories need owner traversal.
	r, err := os.OpenRoot(p)
	must(t, err)
	t.Cleanup(func() {
		_ = r.Close()
		_ = filepath.WalkDir(p, reopenTestDirectory)
	})
	return r, p
}
func TestRefuseSecretArchives(t *testing.T) {
	for _, name := range []string{".env", ".env.local", "id_ed25519", "key.pem", "credentials.json", ".brine"} {
		t.Run(name, func(t *testing.T) {
			data := tarBytes(t, []*tar.Header{{Name: name, Size: 1, Mode: 0600}}, []string{"x"})
			root, _ := staging(t)
			_, err := Extract(t.Context(), bytes.NewReader(data), int64(len(data)), Tar, "", root, Limits{})
			expectRefusal(t, err, "")
		})
	}
}

type fixtureEntry struct {
	name, body string
	mode       fs.FileMode
}

func archiveBytes(t testing.TB, format Format, entries []fixtureEntry) []byte {
	t.Helper()
	if format == SingleFile {
		return []byte(entries[0].body)
	}
	if format == Zip {
		return zipBytes(t, entries)
	}
	headers := make([]*tar.Header, len(entries))
	bodies := make([]string, len(entries))
	for i, e := range entries {
		headers[i] = &tar.Header{Name: e.name, Size: int64(len(e.body)), Mode: 0644}
		bodies[i] = e.body
	}
	data := tarBytes(t, headers, bodies)
	if format == Tar {
		return data
	}
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	_, err := gz.Write(data)
	must(t, err)
	must(t, gz.Close())
	return b.Bytes()
}
func zipBytes(t testing.TB, entries []fixtureEntry) []byte {
	t.Helper()
	var b bytes.Buffer
	w := zip.NewWriter(&b)
	for _, entry := range entries {
		h := &zip.FileHeader{Name: entry.name, Method: zip.Deflate}
		h.SetMode(entry.mode)
		f, err := w.CreateHeader(h)
		must(t, err)
		_, err = f.Write([]byte(entry.body))
		must(t, err)
	}
	must(t, w.Close())
	return b.Bytes()
}
func runExtract(t testing.TB, data []byte, format Format, name string, limits Limits) (Tree, string, error) {
	t.Helper()
	root, p := staging(t)
	tree, err := Extract(t.Context(), bytes.NewReader(data), int64(len(data)), format, name, root, limits)
	return tree, p, err
}
func expectRefusal(t testing.TB, err error, field string) {
	t.Helper()
	var e *Error
	if !errors.As(err, &e) {
		t.Fatalf("expected fixed refusal %s, got %v", field, err)
	}
	if field != "" && e.Field != field {
		t.Fatalf("field %s, want %s", e.Field, field)
	}
	if result.Classify(err).Code() != e.Code {
		t.Fatalf("lost result code: %v", err)
	}
}
func TestEquivalentTreesAndSealing(t *testing.T) {
	entries := []fixtureEntry{{"index.html", "home", 0644}, {"assets/app.js", "opaque", 0644}, {"deep/nested/file.txt", "nested", 0644}}
	var expected Tree
	for _, format := range []Format{Tar, TarGzip, Zip} {
		t.Run(string(format), func(t *testing.T) {
			expected = checkEquivalentFormat(t, format, entries, expected)
		})
	}
}
func checkSealed(t testing.TB, name string, d fs.DirEntry, err error) error {
	t.Helper()
	if err != nil {
		return err
	}
	info, err := d.Info()
	if err != nil {
		return err
	}
	want := fs.FileMode(0444)
	if d.IsDir() {
		want = 0555
	}
	if info.Mode().Perm() != want {
		t.Errorf("unsealed member %s: %v", name, info.Mode())
	}
	return nil
}
func TestSingleFileAndExactIndex(t *testing.T) {
	for _, name := range []string{"index.html", "Index.html", "nested/index.html", "index.html.txt"} {
		t.Run(name, func(t *testing.T) {
			checkIndex(t, name)
		})
	}
}
func TestHundredFiles(t *testing.T) {
	entries := make([]fixtureEntry, 100)
	for i := range entries {
		entries[i] = fixtureEntry{name: fmt.Sprintf("f%03d", i), body: "x"}
	}
	for _, format := range []Format{Tar, TarGzip, Zip} {
		t.Run(string(format), func(t *testing.T) {
			checkHundred(t, format, entries)
		})
	}
}
func TestNamesRefused(t *testing.T) {
	names := []string{"../x", "/abs", "a//b", "a/./b", "a/../b", `a\b`, "x\x00y", "bad\xff", "a\ny", "C:/x", "", ".env", "x/.ENV.local", ".git/config", "id_ed25519", "x.pem", ".brine/x", ".brine", ".aws/config", "x/.ssh/config", ".npmrc", ".netrc", ".pypirc", "id_rsa.pub", "x.key", "x.p12", "x.pfx", ".dockercfg", ".docker/config.json", "x/credentials.json"}
	for _, name := range names {
		t.Run(fmt.Sprintf("%q", name), func(t *testing.T) {
			_, _, err := runExtract(t, []byte("x"), SingleFile, name, Limits{})
			expectRefusal(t, err, "")
		})
	}
}
func TestArchiveEntryTypes(t *testing.T) {
	for _, kind := range []byte{tar.TypeSymlink, tar.TypeLink, tar.TypeChar, tar.TypeBlock, tar.TypeFifo, tar.TypeGNUSparse, 'M', 's'} {
		t.Run(fmt.Sprint(kind), func(t *testing.T) {
			data := archiveBytes(t, Tar, []fixtureEntry{{"entry", "", 0644}})
			data[156] = kind
			fixTarChecksum(data)
			_, _, err := runExtract(t, data, Tar, "", Limits{})
			expectRefusal(t, err, "")
		})
	}
	for _, mode := range []fs.FileMode{fs.ModeSymlink, fs.ModeNamedPipe, fs.ModeDevice, fs.ModeDevice | fs.ModeCharDevice, fs.ModeSocket} {
		t.Run(mode.String(), func(t *testing.T) {
			_, _, err := runExtract(t, zipBytes(t, []fixtureEntry{{"entry", "", mode}}), Zip, "", Limits{})
			expectRefusal(t, err, "artifact.entry_type")
		})
	}
}
func fixTarChecksum(data []byte) {
	for i := 148; i < 156; i++ {
		data[i] = ' '
	}
	var sum int64
	for _, v := range data[:512] {
		sum += int64(v)
	}
	copy(data[148:156], fmt.Sprintf("%06o\x00 ", sum))
}
func TestDuplicatesAndConflicts(t *testing.T) {
	cases := [][]fixtureEntry{{{"a", "1", 0}, {"a", "2", 0}}, {{"a", "1", 0}, {"a/b", "2", 0}}, {{"a/b", "1", 0}, {"a", "2", 0}}}
	for i, entries := range cases {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			checkConflictFormats(t, entries)
		})
	}
}
func TestLimits(t *testing.T) {
	tests := []struct {
		name    string
		entries []fixtureEntry
		bounds  Limits
		field   string
	}{
		{"input", []fixtureEntry{{"a", "hello", 0}}, Limits{InputBytes: 1}, "artifact.input_bytes"},
		{"file", []fixtureEntry{{"a", "hello", 0}}, Limits{FileBytes: 4}, "artifact.file_bytes"},
		{"expanded", []fixtureEntry{{"a", "abc", 0}, {"b", "def", 0}}, Limits{ExpandedBytes: 5}, "artifact.expanded_bytes"},
		{"count", []fixtureEntry{{"a", "1", 0}, {"b", "2", 0}}, Limits{Files: 1}, "artifact.files"},
		{"implicit directories", []fixtureEntry{{"a/b/c", "x", 0}}, Limits{Files: 2}, "artifact.files"},
		{"depth", []fixtureEntry{{strings.Repeat("a/", 32) + "x", "", 0}}, Limits{}, "artifact.depth"},
		{"path", []fixtureEntry{{strings.Repeat("a", 1025), "", 0}}, Limits{}, "artifact.path_bytes"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) { checkLimit(t, tt.entries, tt.bounds, tt.field) })
	}
}
func checkLimit(t *testing.T, entries []fixtureEntry, bounds Limits, field string) {
	for _, format := range []Format{Tar, TarGzip, Zip} {
		_, p, err := runExtract(t, archiveBytes(t, format, entries), format, "", bounds)
		expectRefusal(t, err, field)
		limits, err := normalize(bounds)
		must(t, err)
		assertWriteBounds(t, p, limits)
	}
}
func TestTenThousandAndOneFiles(t *testing.T) {
	entries := make([]fixtureEntry, 10001)
	for i := range entries {
		entries[i].name = fmt.Sprintf("f%05d", i)
	}
	_, _, err := runExtract(t, archiveBytes(t, Zip, entries), Zip, "", Limits{})
	expectRefusal(t, err, "artifact.files")
}
func TestTruncationAndTrailingGarbage(t *testing.T) {
	for _, format := range []Format{Tar, TarGzip, Zip} {
		t.Run(string(format), func(t *testing.T) {
			checkArchiveFraming(t, format)
		})
	}
}
func TestTarSizeAndPAXLies(t *testing.T) {
	data := archiveBytes(t, Tar, []fixtureEntry{{"a", "x", 0}})
	copy(data[124:136], []byte("00000010000\x00"))
	fixTarChecksum(data)
	_, _, err := runExtract(t, data, Tar, "", Limits{})
	expectRefusal(t, err, "")
	data = archiveBytes(t, Tar, []fixtureEntry{{"a", "hello", 0}})
	copy(data[124:136], []byte("00000000001\x00"))
	fixTarChecksum(data)
	_, _, err = runExtract(t, data, Tar, "", Limits{})
	expectRefusal(t, err, "artifact.size")
	for _, pax := range []string{"10 size=9\n", "25 GNU.sparse.size=1\n"} {
		meta := tarBytes(t, []*tar.Header{{Name: "pax", Size: int64(len(pax)), Mode: 0600}}, []string{pax})
		meta[156] = tar.TypeXHeader
		fixTarChecksum(meta)
		payload := archiveBytes(t, Tar, []fixtureEntry{{"a", "x", 0}})
		meta = append(meta[:1024], payload...)
		bad := meta
		_, _, err = runExtract(t, bad, Tar, "", Limits{})
		expectRefusal(t, err, "")
	}
}
func TestZipSizeLiesAndPrefix(t *testing.T) {
	original := archiveBytes(t, Zip, []fixtureEntry{{"a", "hello", 0}})
	central := bytes.Index(original, []byte{'P', 'K', 1, 2})
	tests := []func([]byte) []byte{
		func(b []byte) []byte { binary.LittleEndian.PutUint32(b[22:], 1); return b },
		func(b []byte) []byte { binary.LittleEndian.PutUint32(b[central+24:], 1); return b },
		func(b []byte) []byte { binary.LittleEndian.PutUint32(b[central+24:], 0xffffffff); return b },
		func(b []byte) []byte { return append([]byte("prefix"), b...) },
	}
	for i, change := range tests {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			_, _, err := runExtract(t, change(bytes.Clone(original)), Zip, "", Limits{})
			expectRefusal(t, err, "")
		})
	}
}
func TestGzipBombAndMultistream(t *testing.T) {
	data := archiveBytes(t, TarGzip, []fixtureEntry{{"a", strings.Repeat("x", 1<<20), 0}})
	_, p, err := runExtract(t, data, TarGzip, "", Limits{ExpandedBytes: 1024})
	expectRefusal(t, err, "artifact.expanded_bytes")
	files, err := os.ReadDir(p)
	must(t, err)
	if len(files) != 0 {
		t.Fatal("bomb wrote output")
	}
	data = append(data, data...)
	_, _, err = runExtract(t, data, TarGzip, "", Limits{})
	expectRefusal(t, err, "artifact.trailing")
}
func TestInputExtent(t *testing.T) {
	for _, size := range []int64{-1, 0, 2, 4} {
		root, _ := staging(t)
		_, err := Extract(t.Context(), bytes.NewReader([]byte("abc")), size, SingleFile, "a", root, Limits{})
		expectRefusal(t, err, "")
	}
}

type cancelReaderAt struct {
	*bytes.Reader
	cancel   context.CancelFunc
	verified bool
	size     int64
}

func (r *cancelReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off == r.size {
		r.verified = true
	}
	if r.verified && off >= 1536 && off < r.size {
		r.cancel()
	}
	return r.Reader.ReadAt(p, off)
}
func TestCancellationLeavesOwnedPartialOutput(t *testing.T) {
	data := archiveBytes(t, Tar, []fixtureEntry{{"a", "first", 0}, {"b", "second", 0}})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	root, p := staging(t)
	src := &cancelReaderAt{Reader: bytes.NewReader(data), cancel: cancel, size: int64(len(data))}
	_, err := Extract(ctx, src, int64(len(data)), Tar, "", root, Limits{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("lost cancellation: %v", err)
	}
	info, err := os.Stat(filepath.Join(p, "a"))
	must(t, err)
	if info.Size() != 5 {
		t.Fatal("lost partial file")
	}
	info, err = os.Stat(p)
	must(t, err)
	if info.Mode().Perm() != 0700 {
		t.Fatal("failed extraction sealed staging")
	}
}
func TestContentChangesDigest(t *testing.T) {
	a, _, err := runExtract(t, []byte("a"), SingleFile, "x", Limits{})
	must(t, err)
	b, _, err := runExtract(t, []byte("b"), SingleFile, "x", Limits{})
	must(t, err)
	c, _, err := runExtract(t, []byte("a"), SingleFile, "y", Limits{})
	must(t, err)
	if a.Digest == b.Digest || a.Digest == c.Digest {
		t.Fatal("tree digest did not bind content and path")
	}
}

func TestTarEmbeddedNULNameRefused(t *testing.T) {
	data := archiveBytes(t, Tar, []fixtureEntry{{"safe", "x", 0}})
	copy(data[:100], []byte("safe\x00hidden"))
	fixTarChecksum(data)
	_, _, err := runExtract(t, data, Tar, "", Limits{})
	expectRefusal(t, err, "artifact.path")
}

type interruptedProbe struct{ *bytes.Reader }

func (r interruptedProbe) ReadAt(p []byte, offset int64) (int, error) {
	if offset == r.Size() {
		return 0, context.Canceled
	}
	return r.Reader.ReadAt(p, offset)
}
func TestInputProbePreservesCancellation(t *testing.T) {
	root, p := staging(t)
	_, err := Extract(t.Context(), interruptedProbe{bytes.NewReader([]byte("x"))}, 1, SingleFile, "a", root, Limits{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("lost probe cancellation: %v", err)
	}
	entries, err := os.ReadDir(p)
	must(t, err)
	if len(entries) != 0 {
		t.Fatal("probe interruption wrote output")
	}
}

func checkEquivalentFormat(t *testing.T, format Format, entries []fixtureEntry, expected Tree) Tree {
	data := archiveBytes(t, format, entries)
	tree, p, err := runExtract(t, data, format, "", Limits{})
	must(t, err)
	if tree.InputBytes != int64(len(data)) || tree.ExpandedBytes != 16 || !tree.Index || tree.Depth != 3 || tree.PathBytes != 20 || tree.Directories != 3 {
		t.Fatalf("bad accounting: %+v", tree)
	}
	if expected.Digest != "" && (tree.Digest != expected.Digest || !reflect.DeepEqual(tree.Files, expected.Files)) {
		t.Fatalf("format changed tree: %+v vs %+v", tree, expected)
	}
	must(t, filepath.WalkDir(p, func(name string, d fs.DirEntry, err error) error { return checkSealed(t, name, d, err) }))
	return tree
}

func checkIndex(t *testing.T, name string) {
	tree, _, err := runExtract(t, []byte("x"), SingleFile, name, Limits{})
	must(t, err)
	if tree.Index != (name == "index.html") {
		t.Fatal("wrong index flag")
	}
}

func checkHundred(t *testing.T, format Format, entries []fixtureEntry) {
	tree, _, err := runExtract(t, archiveBytes(t, format, entries), format, "", Limits{})
	must(t, err)
	if len(tree.Files) != 100 || tree.ExpandedBytes != 100 {
		t.Fatalf("bad tree %+v", tree)
	}
}

func checkConflictFormats(t *testing.T, entries []fixtureEntry) {
	for _, format := range []Format{Tar, Zip} {
		_, _, err := runExtract(t, archiveBytes(t, format, entries), format, "", Limits{})
		expectRefusal(t, err, "")
	}
}

func checkArchiveFraming(t *testing.T, format Format) {
	data := archiveBytes(t, format, []fixtureEntry{{"a", "hello", 0}})
	for _, bad := range [][]byte{data[:len(data)/2], append(bytes.Clone(data), []byte("garbage")...)} {
		_, _, err := runExtract(t, bad, format, "", Limits{})
		expectRefusal(t, err, "")
	}
}

func reopenTestDirectory(name string, d fs.DirEntry, err error) error {
	if err != nil {
		return err
	}
	if !d.IsDir() {
		return nil
	}
	return os.Chmod(name, 0700) // #nosec G302,G122 -- This test exclusively owns the private tree; WalkDir does not follow links.
}
func assertWriteBounds(t *testing.T, p string, limits Limits) {
	var total int64
	must(t, filepath.WalkDir(p, func(name string, d fs.DirEntry, err error) error {
		size, err := boundedFileSize(t, d, err, limits.FileBytes)
		total += size
		return err
	}))
	if total > limits.ExpandedBytes {
		t.Fatal("expanded write limit exceeded")
	}
}
func boundedFileSize(t *testing.T, d fs.DirEntry, err error, maxBytes int64) (int64, error) {
	if err != nil {
		return 0, err
	}
	if d.IsDir() {
		return 0, nil
	}
	info, err := d.Info()
	if err != nil {
		return 0, err
	}
	if info.Size() > maxBytes {
		t.Error("per-file write limit exceeded")
	}
	return info.Size(), nil
}
