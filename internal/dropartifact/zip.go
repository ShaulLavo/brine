package dropartifact

import (
	"archive/zip"
	"bufio"
	"bytes"
	"compress/flate"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"io/fs"
	"math"
	"sort"
	"strings"
)

func (s *extraction) zip(src io.ReaderAt, size int64) error {
	if err := zipAdmission(src, size, s.bounds); err != nil {
		return err
	}
	z, err := zip.NewReader(src, size)
	if err != nil {
		return inputError(err)
	}
	if len(z.File) > s.bounds.Files {
		return limit("artifact.files")
	}
	if err = zipLayout(src, size, z); err != nil {
		return err
	}
	for _, f := range z.File {
		if err = s.zipEntry(f); err != nil {
			return err
		}
	}
	return nil
}
func (s *extraction) zipEntry(f *zip.File) error {
	if f.Flags&1 != 0 {
		return refuse("artifact.entry_type")
	}
	if err := zipAttributes(f); err != nil {
		return err
	}
	mode := f.Mode()
	directory := strings.HasSuffix(f.Name, "/")
	if mode.Type() != 0 && mode.Type() != fs.ModeDir {
		return refuse("artifact.entry_type")
	}
	if directory != mode.IsDir() {
		return refuse("artifact.entry_type")
	}
	if f.UncompressedSize64 > math.MaxInt64 {
		return refuse("artifact.size")
	}
	if directory && f.UncompressedSize64 != 0 {
		return refuse("artifact.size")
	}
	raw, err := f.OpenRaw()
	if err != nil {
		return inputError(err)
	}
	compressed := bufio.NewReader(contextReader{ctx: s.ctx, r: raw})
	var r io.Reader = compressed
	if f.Method == zip.Deflate {
		inflater := flate.NewReader(compressed)
		defer func() { _ = inflater.Close() }()
		r = inflater
	} else if f.Method != zip.Store {
		return refuse("artifact.entry_type")
	}
	crc := crc32.NewIEEE()
	content := io.TeeReader(r, crc)
	if directory {
		var extra [1]byte
		if n, err := content.Read(extra[:]); n != 0 || !errors.Is(err, io.EOF) {
			return inputFailure(err, "artifact.size")
		}
		err = s.directory(f.Name)
	} else {
		err = s.file(f.Name, int64(f.UncompressedSize64), content)
	}
	if err != nil {
		return err
	}
	if crc.Sum32() != f.CRC32 {
		return refuse("artifact.archive")
	}
	if _, err = compressed.ReadByte(); !errors.Is(err, io.EOF) {
		return inputFailure(err, "artifact.trailing")
	}
	return nil
}
func readZip(src io.ReaderAt, offset int64, n int) ([]byte, error) {
	if offset < 0 {
		return nil, refuse("artifact.archive")
	}
	b := make([]byte, n)
	if _, err := src.ReadAt(b, offset); err != nil {
		return nil, inputError(err)
	}
	return b, nil
}
func zipLayout(src io.ReaderAt, size int64, z *zip.Reader) error {
	files := append([]*zip.File(nil), z.File...)
	offsets := make(map[*zip.File]int64, len(files))
	for _, file := range files {
		offset, err := file.DataOffset()
		if err != nil {
			return inputError(err)
		}
		offsets[file] = offset
	}
	sort.Slice(files, func(i, j int) bool { return offsets[files[i]] < offsets[files[j]] })
	var cursor int64
	for _, f := range files {
		offsets[f] = cursor
		next, err := zipLocal(src, cursor, f)
		if err != nil {
			return err
		}
		if next < cursor || next > size {
			return refuse("artifact.size")
		}
		cursor = next
	}
	central := cursor
	for _, f := range z.File {
		next, err := zipCentral(src, cursor, offsets[f], f)
		if err != nil {
			return err
		}
		cursor = next
	}
	return zipEnd(src, size, central, cursor, uint64(len(z.File)), z.Comment)
}
func zipLocal(src io.ReaderAt, offset int64, f *zip.File) (int64, error) {
	b, err := readZip(src, offset, 30)
	if err != nil {
		return 0, err
	}
	if binary.LittleEndian.Uint32(b) != 0x04034b50 {
		return 0, refuse("artifact.archive")
	}
	if binary.LittleEndian.Uint16(b[6:]) != f.Flags || binary.LittleEndian.Uint16(b[8:]) != f.Method {
		return 0, refuse("artifact.archive")
	}
	nameLen := int(binary.LittleEndian.Uint16(b[26:]))
	extraLen := int(binary.LittleEndian.Uint16(b[28:]))
	data, err := readZip(src, offset+30, nameLen+extraLen)
	if err != nil {
		return 0, err
	}
	if string(data[:nameLen]) != f.Name {
		return 0, refuse("artifact.archive")
	}
	payload := offset + 30 + int64(len(data))
	actual, err := f.DataOffset()
	if err != nil {
		return 0, inputError(err)
	}
	if payload != actual {
		return 0, refuse("artifact.archive")
	}
	if err = zipLocalSize(b, data[nameLen:], f); err != nil {
		return 0, err
	}
	if payload < 0 || f.CompressedSize64 > math.MaxInt64 {
		return 0, refuse("artifact.size")
	}
	if int64(f.CompressedSize64) > math.MaxInt64-payload {
		return 0, refuse("artifact.size")
	}
	end := payload + int64(f.CompressedSize64)
	if f.Flags&8 == 0 {
		return end, nil
	}
	return zipDescriptor(src, end, f, binary.LittleEndian.Uint32(b[18:]) == math.MaxUint32 || binary.LittleEndian.Uint32(b[22:]) == math.MaxUint32)
}
func zipLocalSize(b, extra []byte, f *zip.File) error {
	compressed := uint64(binary.LittleEndian.Uint32(b[18:]))
	expanded := uint64(binary.LittleEndian.Uint32(b[22:]))
	if compressed == math.MaxUint32 || expanded == math.MaxUint32 {
		var err error
		expanded, compressed, err = zipWideSizes(extra, expanded, compressed)
		if err != nil {
			return err
		}
	}
	crc := binary.LittleEndian.Uint32(b[14:])
	if f.Flags&8 == 0 && (crc != f.CRC32 || compressed != f.CompressedSize64 || expanded != f.UncompressedSize64) {
		return refuse("artifact.size")
	}
	if f.Flags&8 != 0 && ((crc != 0 && crc != f.CRC32) || (compressed != 0 && compressed != f.CompressedSize64) || (expanded != 0 && expanded != f.UncompressedSize64)) {
		return refuse("artifact.size")
	}
	return nil
}
func zip64Extra(extra []byte) ([]byte, error) {
	for len(extra) >= 4 {
		tag := binary.LittleEndian.Uint16(extra)
		n := int(binary.LittleEndian.Uint16(extra[2:]))
		if n > len(extra)-4 {
			return nil, refuse("artifact.archive")
		}
		if tag == 1 {
			return extra[4 : 4+n], nil
		}
		extra = extra[4+n:]
	}
	return nil, refuse("artifact.size")
}
func zipDescriptor(src io.ReaderAt, offset int64, f *zip.File, wide bool) (int64, error) {
	b, err := readZip(src, offset, 4)
	if err != nil {
		return 0, err
	}
	start := offset
	if binary.LittleEndian.Uint32(b) == 0x08074b50 {
		offset += 4
	}
	length := 12
	if wide {
		length = 20
	}
	b, err = readZip(src, offset, length)
	if err != nil {
		return 0, err
	}
	compressed := uint64(binary.LittleEndian.Uint32(b[4:]))
	expanded := uint64(binary.LittleEndian.Uint32(b[8:]))
	if wide {
		compressed = binary.LittleEndian.Uint64(b[4:])
		expanded = binary.LittleEndian.Uint64(b[12:])
	}
	if binary.LittleEndian.Uint32(b) != f.CRC32 || compressed != f.CompressedSize64 || expanded != f.UncompressedSize64 {
		return 0, refuse("artifact.size")
	}
	return start + (offset - start) + int64(length), nil
}
func zipCentral(src io.ReaderAt, cursor, offset int64, f *zip.File) (int64, error) {
	b, err := readZip(src, cursor, 46)
	if err != nil {
		return 0, err
	}
	if binary.LittleEndian.Uint32(b) != 0x02014b50 {
		return 0, refuse("artifact.archive")
	}
	nameLen := int(binary.LittleEndian.Uint16(b[28:]))
	extraLen := int(binary.LittleEndian.Uint16(b[30:]))
	commentLen := int(binary.LittleEndian.Uint16(b[32:]))
	data, err := readZip(src, cursor+46, nameLen+extraLen+commentLen)
	if err != nil {
		return 0, err
	}
	if !bytes.Equal(data[:nameLen], []byte(f.Name)) || string(data[nameLen+extraLen:]) != f.Comment || binary.LittleEndian.Uint16(b[34:]) != 0 {
		return 0, refuse("artifact.archive")
	}
	local := uint64(binary.LittleEndian.Uint32(b[42:]))
	if local == math.MaxUint32 {
		values, err := zip64Extra(data[nameLen : nameLen+extraLen])
		if err != nil {
			return 0, err
		}
		skip := 0
		if binary.LittleEndian.Uint32(b[24:]) == math.MaxUint32 {
			skip += 8
		}
		if binary.LittleEndian.Uint32(b[20:]) == math.MaxUint32 {
			skip += 8
		}
		if len(values) < skip+8 {
			return 0, refuse("artifact.size")
		}
		local = binary.LittleEndian.Uint64(values[skip:])
	}
	if offset < 0 {
		return 0, refuse("artifact.archive")
	}
	if local != uint64(offset) {
		return 0, refuse("artifact.archive")
	}
	return cursor + 46 + int64(len(data)), nil
}
func zipEnd(src io.ReaderAt, size, central, cursor int64, count uint64, comment string) error {
	if central < 0 || cursor < 0 || cursor < central {
		return refuse("artifact.archive")
	}
	end := size - 22 - int64(len(comment))
	b, err := readZip(src, end, 22+len(comment))
	if err != nil {
		return err
	}
	if binary.LittleEndian.Uint32(b) != 0x06054b50 || string(b[22:]) != comment || int(binary.LittleEndian.Uint16(b[20:])) != len(comment) {
		return refuse("artifact.trailing")
	}
	if binary.LittleEndian.Uint16(b[4:]) != 0 || binary.LittleEndian.Uint16(b[6:]) != 0 {
		return refuse("artifact.archive")
	}
	entries := uint64(binary.LittleEndian.Uint16(b[10:]))
	length := uint64(binary.LittleEndian.Uint32(b[12:]))
	offset := uint64(binary.LittleEndian.Uint32(b[16:]))
	if binary.LittleEndian.Uint16(b[8:]) != binary.LittleEndian.Uint16(b[10:]) {
		return refuse("artifact.archive")
	}
	if entries != math.MaxUint16 && entries != count {
		return refuse("artifact.size")
	}
	if offset != math.MaxUint32 && offset != uint64(central) {
		return refuse("artifact.size")
	}
	if length != math.MaxUint32 && length != uint64(cursor)-uint64(central) {
		return refuse("artifact.size")
	}
	if cursor != end {
		return zip64End(src, cursor, end, central, count)
	}
	if entries == math.MaxUint16 || offset == math.MaxUint32 || length == math.MaxUint32 {
		return refuse("artifact.archive")
	}

	return nil
}
func zip64End(src io.ReaderAt, cursor, end, central int64, count uint64) error {
	if central < 0 || cursor < 0 || cursor < central {
		return refuse("artifact.archive")
	}
	if end-cursor != 76 {
		return refuse("artifact.trailing")
	}
	b, err := readZip(src, cursor, 76)
	if err != nil {
		return err
	}
	checks := []bool{
		binary.LittleEndian.Uint32(b) == 0x06064b50, binary.LittleEndian.Uint64(b[4:]) == 44,
		binary.LittleEndian.Uint32(b[16:]) == 0, binary.LittleEndian.Uint32(b[20:]) == 0,
		binary.LittleEndian.Uint64(b[24:]) == count, binary.LittleEndian.Uint64(b[32:]) == count,
		binary.LittleEndian.Uint64(b[40:]) == uint64(cursor)-uint64(central), binary.LittleEndian.Uint64(b[48:]) == uint64(central),
		binary.LittleEndian.Uint32(b[56:]) == 0x07064b50, binary.LittleEndian.Uint32(b[60:]) == 0,
		binary.LittleEndian.Uint64(b[64:]) == uint64(cursor), binary.LittleEndian.Uint32(b[72:]) == 1,
	}
	for _, ok := range checks {
		if !ok {
			return refuse("artifact.archive")
		}
	}
	return nil
}

func zipWideSizes(extra []byte, expanded, compressed uint64) (uint64, uint64, error) {
	values, err := zip64Extra(extra)
	if err != nil {
		return 0, 0, err
	}
	if expanded == math.MaxUint32 {
		if len(values) < 8 {
			return 0, 0, refuse("artifact.size")
		}
		expanded = binary.LittleEndian.Uint64(values)
		values = values[8:]
	}
	if compressed == math.MaxUint32 {
		if len(values) < 8 {
			return 0, 0, refuse("artifact.size")
		}
		compressed = binary.LittleEndian.Uint64(values)
	}
	return expanded, compressed, nil
}

func zipAttributes(f *zip.File) error {
	if f.ExternalAttrs&0x448 != 0 {
		return refuse("artifact.entry_type")
	}
	creator := f.CreatorVersion >> 8
	if creator != 3 && creator != 19 {
		return nil
	}
	kind := f.ExternalAttrs >> 16 & 0170000
	if kind != 0 && kind != 0100000 && kind != 0040000 {
		return refuse("artifact.entry_type")
	}
	return nil
}
