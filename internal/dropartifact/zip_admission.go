package dropartifact

import (
	"bytes"
	"encoding/binary"
	"io"
	"math"
)

type zipDirectory struct {
	offset, length int64
	count          uint64
}

// Bound central-directory allocation before archive/zip builds its File slice.
func zipAdmission(src io.ReaderAt, size int64, bounds Limits) error {
	tail, err := readZip(src, max(0, size-65557), int(min(size, 65557)))
	if err != nil {
		return err
	}
	end := bytes.LastIndex(tail, []byte{'P', 'K', 5, 6})
	if end < 0 || len(tail)-end < 22 {
		return refuse("artifact.archive")
	}
	b := tail[end:]
	if len(b) != 22+int(binary.LittleEndian.Uint16(b[20:])) {
		return refuse("artifact.trailing")
	}
	directory, err := zipDirectoryAt(src, size-int64(len(b)), b)
	if err != nil {
		return err
	}
	if directory.count > 10000 {
		return limit("artifact.files")
	}
	if int(directory.count) > bounds.Files {
		return limit("artifact.files")
	}
	if directory.offset < 0 || directory.length < 0 || directory.offset > size-directory.length {
		return refuse("artifact.archive")
	}
	cursor := directory.offset
	for i := uint64(0); i < directory.count; i++ {
		next, err := zipAdmissionRecord(src, cursor)
		if err != nil {
			return err
		}
		if next > directory.offset+directory.length {
			return refuse("artifact.archive")
		}
		cursor = next
	}
	if cursor != directory.offset+directory.length {
		return refuse("artifact.archive")
	}
	return nil
}
func zipAdmissionRecord(src io.ReaderAt, offset int64) (int64, error) {
	b, err := readZip(src, offset, 46)
	if err != nil {
		return 0, err
	}
	if binary.LittleEndian.Uint32(b) != 0x02014b50 {
		return 0, refuse("artifact.archive")
	}
	n := int64(binary.LittleEndian.Uint16(b[28:])) + int64(binary.LittleEndian.Uint16(b[30:])) + int64(binary.LittleEndian.Uint16(b[32:]))
	return offset + 46 + n, nil
}
func zipDirectoryAt(src io.ReaderAt, end int64, b []byte) (zipDirectory, error) {
	directory := zipDirectory{offset: int64(binary.LittleEndian.Uint32(b[16:])), length: int64(binary.LittleEndian.Uint32(b[12:])), count: uint64(binary.LittleEndian.Uint16(b[10:]))}
	if binary.LittleEndian.Uint16(b[4:]) != 0 || binary.LittleEndian.Uint16(b[6:]) != 0 || binary.LittleEndian.Uint16(b[8:]) != binary.LittleEndian.Uint16(b[10:]) {
		return zipDirectory{}, refuse("artifact.archive")
	}
	wide := directory.offset == math.MaxUint32 || directory.length == math.MaxUint32 || directory.count == math.MaxUint16
	// archive/zip reads until a non-central signature, not the declared count.
	// A plain directory must therefore end at EOCD; a wide one at ZIP64 EOCD.
	if !wide && directory.offset <= end && directory.length == end-directory.offset {
		return directory, nil
	}
	locator, err := readZip(src, end-20, 20)
	if err != nil {
		return zipDirectory{}, err
	}
	if binary.LittleEndian.Uint32(locator) != 0x07064b50 {
		return zipDirectory{}, refuse("artifact.archive")
	}
	offset := binary.LittleEndian.Uint64(locator[8:])
	if offset > math.MaxInt64 || offset > uint64(max(0, end-76)) {
		return zipDirectory{}, refuse("artifact.archive")
	}
	record, err := readZip(src, int64(offset), 56)
	if err != nil {
		return zipDirectory{}, err
	}
	if binary.LittleEndian.Uint32(record) != 0x06064b50 {
		return zipDirectory{}, refuse("artifact.archive")
	}
	length := binary.LittleEndian.Uint64(record[40:])
	start := binary.LittleEndian.Uint64(record[48:])
	if start > math.MaxInt64 || length > math.MaxInt64 {
		return zipDirectory{}, refuse("artifact.archive")
	}
	resolved := zipDirectory{offset: int64(start), length: int64(length), count: binary.LittleEndian.Uint64(record[32:])}
	if err := zip64End(src, int64(offset), end, resolved.offset, resolved.count); err != nil {
		return zipDirectory{}, err
	}
	if directory.offset != math.MaxUint32 && directory.offset != resolved.offset {
		return zipDirectory{}, refuse("artifact.archive")
	}
	if directory.length != math.MaxUint32 && directory.length != resolved.length {
		return zipDirectory{}, refuse("artifact.archive")
	}
	if directory.count != math.MaxUint16 && directory.count != resolved.count {
		return zipDirectory{}, refuse("artifact.archive")
	}
	return resolved, nil
}
