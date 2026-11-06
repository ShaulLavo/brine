package dropartifact

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"strconv"
	"strings"
)

func (s *extraction) gzip(r io.Reader) error {
	raw := bufio.NewReader(contextReader{ctx: s.ctx, r: r})
	gz, err := gzip.NewReader(raw)
	if err != nil {
		return inputError(err)
	}
	defer func() { _ = gz.Close() }()
	gz.Multistream(false)
	if err = s.tar(gz); err != nil {
		return err
	}
	var extra [1]byte
	if n, err := raw.Read(extra[:]); n != 0 || err != io.EOF {
		return inputFailure(err, "artifact.trailing")
	}
	return nil
}
func (s *extraction) tar(r io.Reader) error {
	// Header and padding expansion is bounded separately from file payloads.
	budget := s.bounds.ExpandedBytes + int64(s.bounds.Files)*(int64(s.bounds.PathBytes)+2048) + 1024
	bounded := &io.LimitedReader{R: contextReader{ctx: s.ctx, r: r}, N: budget + 1}
	for {
		block := make([]byte, 512)
		if _, err := io.ReadFull(bounded, block); err != nil {
			return inputError(err)
		}
		if zeroBlock(block) {
			return s.tarEnd(bounded)
		}
		if err := s.tarEntry(bounded, block); err != nil {
			return err
		}
		if bounded.N <= 0 {
			return limit("artifact.expanded_bytes")
		}
	}
}
func (s *extraction) tarEnd(r *io.LimitedReader) error {
	var block [512]byte
	if _, err := io.ReadFull(r, block[:]); err != nil {
		return inputError(err)
	}
	if !zeroBlock(block[:]) {
		return refuse("artifact.trailing")
	}
	for {
		n, err := r.Read(block[:])
		if !zeroBlock(block[:n]) {
			return refuse("artifact.trailing")
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return inputError(err)
		}
	}
	if r.N <= 0 {
		return limit("artifact.expanded_bytes")
	}
	return nil
}
func (s *extraction) tarEntry(r io.Reader, block []byte) error {
	h, kind, err := decodeTarHeader(block)
	if err != nil {
		return err
	}
	if kind == tar.TypeXHeader || kind == tar.TypeGNULongName {
		return s.extendedTarEntry(r, h, kind)
	}
	return s.tarPayload(r, h, kind)
}
func (s *extraction) tarPayload(r io.Reader, h *tar.Header, kind byte) error {
	switch kind {
	case tar.TypeReg, byte(0):
		if err := s.file(h.Name, h.Size, io.LimitReader(r, h.Size)); err != nil {
			return err
		}
	case tar.TypeDir:
		if h.Size != 0 {
			return refuse("artifact.size")
		}
		if err := s.directory(h.Name); err != nil {
			return err
		}
	default:
		return refuse("artifact.entry_type")
	}
	return tarPadding(r, h.Size)
}
func decodeTarHeader(block []byte) (*tar.Header, byte, error) {
	if !canonicalTarString(block[:100]) || (bytes.Equal(block[257:263], []byte("ustar\x00")) && !canonicalTarString(block[345:500])) {
		return nil, 0, refuse("artifact.path")
	}
	kind := block[156]
	if kind != tar.TypeReg && kind != 0 && kind != tar.TypeDir && kind != tar.TypeXHeader && kind != tar.TypeGNULongName {
		return nil, kind, refuse("artifact.entry_type")
	}
	if kind != tar.TypeXHeader && kind != tar.TypeGNULongName {
		h, err := tar.NewReader(bytes.NewReader(block)).Next()
		if err != nil {
			return nil, kind, refuse("artifact.archive")
		}
		return h, kind, nil
	}
	expected, err := strconv.ParseInt(strings.Trim(string(block[148:156]), " \x00"), 8, 64)
	var checksum int64
	for i, b := range block {
		if i >= 148 && i < 156 {
			b = ' '
		}
		checksum += int64(b)
	}
	if err != nil || checksum != expected {
		return nil, kind, refuse("artifact.archive")
	}
	copyBlock := bytes.Clone(block)
	copyBlock[156] = tar.TypeReg
	checksum += int64(tar.TypeReg) - int64(kind)
	copy(copyBlock[148:156], fmt.Sprintf("%06o\x00 ", checksum))
	h, err := tar.NewReader(bytes.NewReader(copyBlock)).Next()
	if err != nil {
		return nil, kind, refuse("artifact.archive")
	}
	return h, kind, nil
}
func (s *extraction) extendedTarEntry(r io.Reader, meta *tar.Header, kind byte) error {
	if meta.Size < 1 || meta.Size > int64(s.bounds.PathBytes)+4096 {
		return limit("artifact.path_bytes")
	}
	data := make([]byte, meta.Size)
	if _, err := io.ReadFull(r, data); err != nil {
		return inputError(err)
	}
	if err := tarPadding(r, meta.Size); err != nil {
		return err
	}
	var next [512]byte
	if _, err := io.ReadFull(r, next[:]); err != nil {
		return inputError(err)
	}
	h, nextKind, err := decodeTarHeader(next[:])
	if err != nil {
		return err
	}
	if nextKind != tar.TypeReg && nextKind != byte(0) && nextKind != tar.TypeDir {
		return refuse("artifact.entry_type")
	}
	if kind == tar.TypeGNULongName {
		if data[len(data)-1] != 0 {
			return refuse("artifact.archive")
		}
		h.Name = string(data[:len(data)-1])
	} else if err = applyPAX(h, data); err != nil {
		return err
	}
	return s.tarPayload(r, h, nextKind)
}
func applyPAX(h *tar.Header, data []byte) error {
	seen := make(map[string]bool)
	for len(data) > 0 {
		key, value, rest, err := paxRecord(data)
		if err != nil {
			return err
		}
		if seen[key] {
			return refuse("artifact.archive")
		}
		seen[key] = true
		if err = applyPAXValue(h, key, value); err != nil {
			return err
		}
		data = rest
	}
	return nil
}
func paxRecord(data []byte) (string, string, []byte, error) {
	space := bytes.IndexByte(data, ' ')
	if space < 1 {
		return "", "", nil, refuse("artifact.archive")
	}
	length, err := strconv.Atoi(string(data[:space]))
	if err != nil || length <= space+2 || length > len(data) || data[length-1] != '\n' {
		return "", "", nil, refuse("artifact.archive")
	}
	record := data[space+1 : length-1]
	key, value, ok := strings.Cut(string(record), "=")
	if !ok || key == "" {
		return "", "", nil, refuse("artifact.archive")
	}
	return key, value, data[length:], nil
}
func applyPAXValue(h *tar.Header, key, value string) error {
	switch key {
	case "path":
		h.Name = value
	case "size":
		size, err := strconv.ParseInt(value, 10, 64)
		if err != nil || size != h.Size {
			return refuse("artifact.size")
		}
	case "mtime", "atime", "ctime", "uid", "gid", "uname", "gname", "LIBARCHIVE.creationtime":
	// Metadata is not applied to the output filesystem.
	default:
		if !strings.HasPrefix(key, "SCHILY.xattr.") && !strings.HasPrefix(key, "LIBARCHIVE.xattr.") {
			return refuse("artifact.entry_type")
		}
	}
	return nil
}
func tarPadding(r io.Reader, size int64) error {
	var pad [512]byte
	n := (512 - size%512) % 512
	if _, err := io.ReadFull(r, pad[:n]); err != nil {
		return inputError(err)
	}
	if !zeroBlock(pad[:n]) {
		return refuse("artifact.size")
	}
	return nil
}
func zeroBlock(block []byte) bool {
	for _, b := range block {
		if b != 0 {
			return false
		}
	}
	return true
}

func canonicalTarString(field []byte) bool {
	_, tail, found := bytes.Cut(field, []byte{0})
	return !found || zeroBlock(tail)
}
