// Package dropartifact extracts bounded static content into private staging.
package dropartifact

import (
	"context"
	"errors"
	"io"
	"os"
)

type Format string

const (
	SingleFile Format = "file"
	Tar        Format = "tar"
	TarGzip    Format = "tar+gzip"
	Zip        Format = "zip"
)

type Limits struct {
	InputBytes, ExpandedBytes, FileBytes int64
	// Files bounds all distinct tree members, including implicit directories.
	Files, Depth, PathBytes int
}
type File struct {
	Path   string
	Size   int64
	SHA256 string
}
type Tree struct {
	Files                         []File
	InputBytes, ExpandedBytes     int64
	Digest                        string
	Index                         bool
	Directories, Depth, PathBytes int
}

// Extract requires immutable input and an exclusively owned, empty, private root.
// The caller must pin the intended root without following links before opening
// os.Root. Its original pathname provenance cannot be recovered from os.Root.
// Extraction opens the bound descriptor, rejects links and mount crossings below
// it, syncs contents and directories, then seals files 0444 and directories 0555.
// On failure it leaves bounded partial output for the caller's ownership-aware
// operation recovery. It never recursively removes or closes the caller's root.
func Extract(ctx context.Context, src io.ReaderAt, size int64, format Format, fileName string, dst *os.Root, limits Limits) (Tree, error) {
	if err := ctx.Err(); err != nil {
		return Tree{}, err
	}
	bounds, err := normalize(limits)
	if err != nil {
		return Tree{}, err
	}
	if src == nil || dst == nil || size < 0 {
		return Tree{}, refuse("artifact.input")
	}
	if size > bounds.InputBytes {
		return Tree{}, limit("artifact.input_bytes")
	}
	if format != SingleFile && format != Tar && format != TarGzip && format != Zip {
		return Tree{}, refuse("artifact.format")
	}
	src = contextReaderAt{ctx: ctx, r: src}
	if err = verifyInput(ctx, src, size); err != nil {
		return Tree{}, err
	}
	root, err := openDestination(dst)
	if err != nil {
		return Tree{}, err
	}
	defer func() { _ = root.Close() }()
	s := extraction{ctx: ctx, root: root, bounds: bounds, input: size, dirs: map[string]bool{"": true}, members: make(map[string]bool), declared: make(map[string]bool)}
	switch format {
	case SingleFile:
		err = s.file(fileName, size, io.NewSectionReader(src, 0, size))
	case Tar:
		err = s.tar(io.NewSectionReader(src, 0, size))
	case TarGzip:
		err = s.gzip(io.NewSectionReader(src, 0, size))
	case Zip:
		err = s.zip(src, size)
	}
	if err != nil {
		return Tree{}, err
	}
	if err = s.seal(); err != nil {
		return Tree{}, err
	}
	return s.tree(), nil
}
func normalize(in Limits) (Limits, error) {
	max := Limits{InputBytes: 64 << 20, ExpandedBytes: 64 << 20, FileBytes: 64 << 20, Files: 10000, Depth: 32, PathBytes: 1024}
	values := []struct {
		value   *int64
		ceiling int64
	}{{&in.InputBytes, max.InputBytes}, {&in.ExpandedBytes, max.ExpandedBytes}, {&in.FileBytes, max.FileBytes}}
	for _, v := range values {
		if err := bound64(v.value, v.ceiling); err != nil {
			return Limits{}, err
		}
	}
	counts := []struct {
		value   *int
		ceiling int
	}{{&in.Files, max.Files}, {&in.Depth, max.Depth}, {&in.PathBytes, max.PathBytes}}
	for _, v := range counts {
		if err := boundInt(v.value, v.ceiling); err != nil {
			return Limits{}, err
		}
	}
	return in, nil
}
func bound64(v *int64, max int64) error {
	if *v == 0 {
		*v = max
	}
	if *v < 0 || *v > max {
		return refuse("artifact.limits")
	}
	return nil
}
func boundInt(v *int, max int) error {
	if *v == 0 {
		*v = max
	}
	if *v < 0 || *v > max {
		return refuse("artifact.limits")
	}
	return nil
}
func verifyInput(ctx context.Context, src io.ReaderAt, size int64) error {
	src = contextReaderAt{ctx: ctx, r: src}
	var probe [1]byte
	if size > 0 {
		n, err := src.ReadAt(probe[:], size-1)
		if err != nil && !errors.Is(err, io.EOF) {
			return inputError(err)
		}
		if n != 1 {
			return refuse("artifact.input")
		}
	}
	n, err := src.ReadAt(probe[:], size)
	if !errors.Is(err, io.EOF) {
		return inputError(err)
	}
	if n != 0 {
		return refuse("artifact.input")
	}
	return nil
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}
func inputError(err error) error {
	return inputFailure(err, "artifact.archive")
}
func inputFailure(err error, field string) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return refuse(field)
}

type contextReaderAt struct {
	ctx context.Context
	r   io.ReaderAt
}

func (r contextReaderAt) ReadAt(p []byte, offset int64) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.ReadAt(p, offset)
}
