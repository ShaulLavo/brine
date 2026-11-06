package cli

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ShaulLavo/brine/internal/dispatch"
	"github.com/ShaulLavo/brine/internal/jobs"
	"github.com/ShaulLavo/brine/internal/result"
	"golang.org/x/sys/unix"
)

const dropInputLimit = 64 << 20

func dropHash(raw []byte) string {
	h := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(h[:])
}
func dropCapability() (string, string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw[:]), dropHash(raw[:]), nil
}

type dropPacket struct {
	bytes    []byte
	format   string
	fileName string
}

// packDrop uses sorted tar members, fixed metadata and gzip header fields. The
// bounded writer refuses before allocation or output can exceed the input cap.
func packDrop(path string) (dropPacket, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return dropPacket{}, err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return dropPacket{}, err
	}
	if info.Mode().IsRegular() {
		return packDropFile(path, info)
	}
	if !info.IsDir() {
		return dropPacket{}, result.New(result.InvalidUsage, nil)
	}
	var names []string
	var expanded int64
	err = filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		return collectDropPath(path, p, d, err, &names, &expanded)
	})
	if err != nil {
		return dropPacket{}, err
	}
	slices.Sort(names)
	var buf bytes.Buffer
	bounded := dropBuffer{buffer: &buf}
	zipped, err := gzip.NewWriterLevel(bounded, gzip.DefaultCompression)
	if err != nil {
		return dropPacket{}, err
	}
	writer := tar.NewWriter(zipped)
	for _, name := range names {
		if err = packDropMember(writer, path, name); err != nil {
			break
		}
	}
	err = errors.Join(err, writer.Close(), zipped.Close())
	if err != nil {
		return dropPacket{}, err
	}
	return dropPacket{bytes: buf.Bytes(), format: "tar+gzip"}, nil
}
func collectDropPath(root, path string, d fs.DirEntry, err error, names *[]string, expanded *int64) error {
	if err != nil {
		return err
	}
	if path == root {
		return nil
	}
	if d.Type()&os.ModeSymlink != 0 || !d.IsDir() && !d.Type().IsRegular() {
		return result.New(result.InvalidUsage, nil)
	}
	info, err := d.Info()
	if err != nil {
		return err
	}
	if info.Mode().IsRegular() {
		if info.Size() < 0 || info.Size() > dropInputLimit-*expanded {
			return result.New(result.InvalidUsage, nil)
		}
		*expanded += info.Size()
	}
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return err
	}
	if len(*names) >= 10000 || len(rel) > 1024 || strings.Count(filepath.ToSlash(rel), "/") >= 32 {
		return result.New(result.InvalidUsage, nil)
	}
	*names = append(*names, rel)
	return nil
}
func openDropSource(path string, expected os.FileInfo) (*os.File, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), "drop-source")
	actual, err := f.Stat()
	if err != nil || !actual.Mode().IsRegular() || !os.SameFile(actual, expected) || actual.Size() != expected.Size() {
		_ = f.Close()
		return nil, result.New(result.InvalidUsage, nil)
	}
	return f, nil
}
func packDropFile(path string, info os.FileInfo) (dropPacket, error) {
	if info.Size() <= 0 || info.Size() > dropInputLimit {
		return dropPacket{}, result.New(result.InvalidUsage, nil)
	}
	f, err := openDropSource(path, info)
	if err != nil {
		return dropPacket{}, err
	}
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(io.LimitReader(f, dropInputLimit+1))
	if err != nil || int64(len(raw)) != info.Size() {
		return dropPacket{}, result.New(result.InvalidUsage, err)
	}
	format := "file"
	lower := strings.ToLower(path)
	if strings.HasSuffix(lower, ".tar.gz") || strings.HasSuffix(lower, ".tgz") {
		format = "tar+gzip"
	} else if strings.HasSuffix(lower, ".tar") {
		format = "tar"
	} else if strings.HasSuffix(lower, ".zip") {
		format = "zip"
	}
	fileName := ""
	if format == "file" {
		fileName = filepath.Base(path)
	}
	return dropPacket{bytes: raw, format: format, fileName: fileName}, nil
}
func packDropMember(writer *tar.Writer, root, name string) error {
	path := filepath.Join(root, name)
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	header := &tar.Header{Name: filepath.ToSlash(name), Mode: 0644, Size: info.Size(), Typeflag: tar.TypeReg, Format: tar.FormatUSTAR}
	if info.IsDir() {
		header.Typeflag = tar.TypeDir
		header.Mode = 0755
		header.Size = 0
		header.Name += "/"
	}
	if err = writer.WriteHeader(header); err != nil {
		return err
	}
	if info.IsDir() {
		return nil
	}
	f, err := openDropSource(path, info)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	n, err := io.Copy(writer, io.LimitReader(f, dropInputLimit+1))
	if n != info.Size() {
		return result.New(result.InvalidUsage, err)
	}
	return err
}

type dropBuffer struct{ buffer *bytes.Buffer }

func (b dropBuffer) Write(p []byte) (int, error) {
	if len(p) > dropInputLimit-b.buffer.Len() {
		return 0, result.New(result.InvalidUsage, nil)
	}
	return b.buffer.Write(p)
}
func sendDropChunks(ctx context.Context, call func(context.Context, string, any) (result.Envelope, error), id string, raw []byte) error {
	if !jobs.ValidID(id) {
		return result.New(result.TransportInvalidResponse, nil)
	}
	for offset := 0; offset < len(raw); offset += dispatch.DropChunkLimit {
		chunk := raw[offset:min(offset+dispatch.DropChunkLimit, len(raw))]
		a := dispatch.DropChunkArgs{OperationID: id, Offset: int64(offset), Data: base64.StdEncoding.EncodeToString(chunk), Digest: dropHash(chunk)}
		response, err := call(ctx, "drop_upload_chunk", a)
		if err != nil {
			return err
		}
		r, ok := response.Data.(dispatch.DropChunkResult)
		if !response.OK || !ok || r.OperationID != id || r.Offset != a.Offset || r.Digest != a.Digest || r.CommittedLength != int64(offset+len(chunk)) {
			return result.New(result.TransportInvalidResponse, nil)
		}
	}
	return nil
}

// A bounded read-only poll waits for admission; it never resubmits a dead worker.
func awaitDropUpload(ctx context.Context, call func(context.Context, string, any) (result.Envelope, error), id string) error {
	deadline, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	for {
		response, err := call(deadline, "drop_upload_status", dispatch.DropUploadStatusArgs{OperationID: id})
		if err != nil {
			return err
		}
		status, ok := response.Data.(dispatch.DropUploadProgress)
		if !ok || status.OperationID != id {
			return result.New(result.TransportInvalidResponse, nil)
		}
		if status.State == "awaiting_input" {
			return nil
		}
		if status.State == "recovery_required" || status.State == "reaped" {
			return result.New(result.RecoveryRequired, nil)
		}
		select {
		case <-deadline.Done():
			return deadline.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
}
