//go:build linux

package dropartifact

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func zip64Fixture(lie bool) []byte {
	var b bytes.Buffer
	write := func(value any) { _ = binary.Write(&b, binary.LittleEndian, value) }
	body := []byte("hello")
	crc := crc32.ChecksumIEEE(body)
	extra := make([]byte, 20)
	binary.LittleEndian.PutUint16(extra, 1)
	binary.LittleEndian.PutUint16(extra[2:], 16)
	binary.LittleEndian.PutUint64(extra[4:], uint64(len(body)))
	binary.LittleEndian.PutUint64(extra[12:], uint64(len(body)))
	if lie {
		binary.LittleEndian.PutUint64(extra[4:], 1)
	}
	write(uint32(0x04034b50))
	write(uint16(45))
	write(uint16(0))
	write(uint16(0))
	write(uint32(0))
	write(crc)
	write(uint32(0xffffffff))
	write(uint32(0xffffffff))
	write(uint16(1))
	write(uint16(20))
	_ = b.WriteByte('a')
	_, _ = b.Write(extra)
	_, _ = b.Write(body)
	central := uint64(len(b.Bytes()))
	write(uint32(0x02014b50))
	write(uint16(45))
	write(uint16(45))
	write(uint16(0))
	write(uint16(0))
	write(uint32(0))
	write(crc)
	write(uint32(0xffffffff))
	write(uint32(0xffffffff))
	write(uint16(1))
	write(uint16(20))
	write(uint16(0))
	write(uint16(0))
	write(uint16(0))
	write(uint32(0))
	write(uint32(0))
	_ = b.WriteByte('a')
	_, _ = b.Write(extra)
	length := uint64(len(b.Bytes())) - central
	wide := uint64(len(b.Bytes()))
	write(uint32(0x06064b50))
	write(uint64(44))
	write(uint16(45))
	write(uint16(45))
	write(uint32(0))
	write(uint32(0))
	write(uint64(1))
	write(uint64(1))
	write(length)
	write(central)
	write(uint32(0x07064b50))
	write(uint32(0))
	write(wide)
	write(uint32(1))
	write(uint32(0x06054b50))
	write(uint16(0))
	write(uint16(0))
	write(uint16(0xffff))
	write(uint16(0xffff))
	write(uint32(0xffffffff))
	write(uint32(0xffffffff))
	write(uint16(0))
	return b.Bytes()
}
func TestZip64AndSizeLie(t *testing.T) {
	for _, lie := range []bool{false, true} {
		data := zip64Fixture(lie)
		tree, _, err := runExtract(t, data, Zip, "", Limits{})
		if lie {
			expectRefusal(t, err, "")
			continue
		}
		must(t, err)
		if len(tree.Files) != 1 || tree.ExpandedBytes != 5 {
			t.Fatalf("bad ZIP64 tree %+v", tree)
		}
	}
}
func TestPAXAndGNUPaths(t *testing.T) {
	name := strings.Repeat("a", 200) + "/file"
	for _, format := range []tar.Format{tar.FormatPAX, tar.FormatGNU} {
		data := tarBytes(t, []*tar.Header{{Name: name, Size: 5, Mode: 0644, Format: format}}, []string{"hello"})
		tree, _, err := runExtract(t, data, Tar, "", Limits{})
		must(t, err)
		single, _, err := runExtract(t, []byte("hello"), SingleFile, name, Limits{})
		must(t, err)
		if tree.Digest != single.Digest {
			t.Fatal("metadata changed tree digest")
		}
	}
}
func TestExplicitDirectoriesAndNestedArchives(t *testing.T) {
	data := tarBytes(t, []*tar.Header{{Name: "dir/", Typeflag: tar.TypeDir, Mode: 0700}, {Name: "dir/file.zip", Size: 3, Mode: 0600}}, []string{"", "PK!"})
	tree, _, err := runExtract(t, data, Tar, "", Limits{})
	must(t, err)
	if tree.Directories != 1 || len(tree.Files) != 1 || tree.Files[0].Size != 3 {
		t.Fatalf("expanded nested archive %+v", tree)
	}
}
func TestZipHiddenCompressedGarbage(t *testing.T) {
	data := archiveBytes(t, Zip, []fixtureEntry{{"a", "hello", 0}})
	z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	must(t, err)
	offset, err := z.File[0].DataOffset()
	must(t, err)
	compressed := z.File[0].CompressedSize64
	if compressed > 1024 || offset < 0 || offset > 1024 {
		t.Fatal("unexpected fixture size")
		return
	}
	end := int(offset) + int(compressed)
	central := bytes.Index(data, []byte{'P', 'K', 1, 2})
	if central < 0 || central > 1024 {
		t.Fatal("unexpected central directory")
		return
	}
	bad := append(bytes.Clone(data[:end]), byte('!'))
	bad = append(bad, data[end:]...)
	binary.LittleEndian.PutUint32(bad[end+1+8:], uint32(compressed+1))
	binary.LittleEndian.PutUint32(bad[central+1+20:], uint32(compressed+1))
	binary.LittleEndian.PutUint32(bad[len(bad)-22+16:], uint32(central+1))
	_, p, err := runExtract(t, bad, Zip, "", Limits{})
	expectRefusal(t, err, "artifact.trailing")
	info, err := os.Stat(filepath.Join(p, "a"))
	must(t, err)
	if info.Size() != 5 {
		t.Fatal("wrote compressed garbage")
	}
}
