package dropartifact

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"path"
	"strings"
)

type extraction struct {
	ctx              context.Context
	root             *destination
	bounds           Limits
	input, expanded  int64
	files            []File
	dirs             map[string]bool
	members          map[string]bool
	declared         map[string]bool
	index            bool
	depth, pathBytes int
	buffer           [32 << 10]byte
}

func (s *extraction) admit(name string, dir bool) (string, error) {
	name, err := cleanName(name, dir, s.bounds)
	if err != nil {
		return "", err
	}
	if s.declared[name] {
		return "", refuse("artifact.duplicate")
	}
	if oldDir, ok := s.members[name]; ok && (!oldDir || !dir) {
		return "", refuse("artifact.conflict")
	}
	if err = s.parents(path.Dir(name)); err != nil {
		return "", err
	}
	if err = s.member(name, dir); err != nil {
		return "", err
	}
	s.declared[name] = true
	s.depth = max(s.depth, strings.Count(name, "/")+1)
	s.pathBytes = max(s.pathBytes, len(name))
	return name, nil
}
func (s *extraction) member(name string, dir bool) error {
	if _, ok := s.members[name]; ok {
		return nil
	}
	if len(s.members) >= s.bounds.Files {
		return limit("artifact.files")
	}
	s.members[name] = dir
	return nil
}
func (s *extraction) parents(name string) error {
	if name == "." || name == "" {
		return nil
	}
	if dir, exists := s.members[name]; exists && !dir {
		return refuse("artifact.conflict")
	}
	if s.dirs[name] {
		return nil
	}
	if err := s.parents(path.Dir(name)); err != nil {
		return err
	}
	if err := s.member(name, true); err != nil {
		return err
	}
	if err := s.root.mkdir(name); err != nil {
		return err
	}
	s.dirs[name] = true
	return nil
}
func (s *extraction) directory(name string) error {
	if name == "./" {
		return nil
	}
	name, err := s.admit(name, true)
	if err != nil {
		return err
	}
	return s.parents(name)
}
func (s *extraction) file(name string, size int64, r io.Reader) error {
	if size < 0 {
		return refuse("artifact.size")
	}
	if size > s.bounds.FileBytes {
		return limit("artifact.file_bytes")
	}
	if size > s.bounds.ExpandedBytes-s.expanded {
		return limit("artifact.expanded_bytes")
	}
	name, err := s.admit(name, false)
	if err != nil {
		return err
	}
	f, err := s.root.create(name)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	destination := &destinationWriter{Writer: f}
	n, err := io.CopyBuffer(io.MultiWriter(destination, h), io.LimitReader(contextReader{ctx: s.ctx, r: r}, size), s.buffer[:])
	s.expanded += n
	if destination.err != nil {
		return filesystem(destination.err)
	}
	if err != nil {
		return inputError(err)
	}
	if n != size {
		return refuse("artifact.size")
	}
	var extra [1]byte
	nread, err := contextReader{ctx: s.ctx, r: r}.Read(extra[:])
	if nread != 0 || !errors.Is(err, io.EOF) {
		return inputError(err)
	}
	if err = f.Close(); err != nil {
		return filesystem(err)
	}
	s.files = append(s.files, File{Path: name, Size: n, SHA256: hex.EncodeToString(h.Sum(nil))})
	s.index = s.index || name == "index.html"
	return nil
}

type destinationWriter struct {
	io.Writer
	err error
}

func (w *destinationWriter) Write(p []byte) (int, error) {
	n, err := w.Writer.Write(p)
	if n < len(p) && err == nil {
		err = io.ErrShortWrite
	}
	w.err = err
	return n, err
}
