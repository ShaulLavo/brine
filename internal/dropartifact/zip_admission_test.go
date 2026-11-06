//go:build linux

package dropartifact

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"testing"
)

func TestZipAdmissionTrailingCentralRecords(t *testing.T) {
	base := zipBytes(t, []fixtureEntry{{"a", "x", 0}})
	end := len(base) - 22
	offset := int(binary.LittleEndian.Uint32(base[end+16:]))
	record := base[offset:end]
	data := append(bytes.Clone(base[:end]), bytes.Repeat(record, 65536)...)
	data = append(data, base[end:]...)
	bounds, err := normalize(Limits{})
	must(t, err)
	t.Logf("input=%d bytes, declared records=1, physical central records=65537", len(data))
	if err := zipAdmission(bytes.NewReader(data), int64(len(data)), bounds); err == nil {
		t.Fatal("admission accepted 65537 physical central records with declared count 1")
	}
}

func TestZipAdmissionLayouts(t *testing.T) {
	plain := zipBytes(t, []fixtureEntry{{"index.html", "hello", 0}})
	comment := append(bytes.Clone(plain), []byte("archive comment")...)
	binary.LittleEndian.PutUint16(comment[len(plain)-2:], 15)
	fixtures := []struct {
		name string
		data []byte
	}{
		{"plain", plain},
		{"comment", comment},
		{"empty", zipBytes(t, nil)},
		{"zip64_sentinels", zip64Fixture(false)},
		{"zip64_non_sentinels", zipAdmissionWideFixture()},
	}
	for _, fixture := range fixtures {
		t.Run(fixture.name, func(t *testing.T) {
			checkZipAdmissionLayout(t, fixture.data)
		})
	}
}

func checkZipAdmissionLayout(t *testing.T, data []byte) {
	t.Helper()
	bounds, err := normalize(Limits{})
	must(t, err)
	must(t, zipAdmission(bytes.NewReader(data), int64(len(data)), bounds))
	z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	must(t, err)
	must(t, zipLayout(bytes.NewReader(data), int64(len(data)), z))
}

func zipAdmissionWideFixture() []byte {
	data := zip64Fixture(false)
	end := len(data) - 22
	wide := end - 76
	binary.LittleEndian.PutUint16(data[end+8:], 1)
	binary.LittleEndian.PutUint16(data[end+10:], 1)
	binary.LittleEndian.PutUint32(data[end+12:], uint32(binary.LittleEndian.Uint64(data[wide+40:])))
	binary.LittleEndian.PutUint32(data[end+16:], uint32(binary.LittleEndian.Uint64(data[wide+48:])))
	return data
}

func TestZipAdmissionPartialSentinels(t *testing.T) {
	fixtures := []struct {
		name   string
		change func([]byte)
	}{
		{"count", func(b []byte) {
			binary.LittleEndian.PutUint16(b[8:], 0xffff)
			binary.LittleEndian.PutUint16(b[10:], 0xffff)
		}},
		{"length", func(b []byte) { binary.LittleEndian.PutUint32(b[12:], 0xffffffff) }},
		{"offset", func(b []byte) { binary.LittleEndian.PutUint32(b[16:], 0xffffffff) }},
	}
	for _, fixture := range fixtures {
		t.Run(fixture.name, func(t *testing.T) {
			data := zipAdmissionWideFixture()
			fixture.change(data[len(data)-22:])
			checkZipAdmissionLayout(t, data)
		})
	}
}

func TestZipAdmissionConflictingClassicDirectory(t *testing.T) {
	fixtures := []struct {
		name   string
		change func([]byte)
	}{
		{"count", func(b []byte) { binary.LittleEndian.PutUint16(b[8:], 2); binary.LittleEndian.PutUint16(b[10:], 2) }},
		{"length", func(b []byte) { binary.LittleEndian.PutUint32(b[12:], binary.LittleEndian.Uint32(b[12:])-1) }},
		{"offset", func(b []byte) { binary.LittleEndian.PutUint32(b[16:], binary.LittleEndian.Uint32(b[16:])+1) }},
		{"disk_count", func(b []byte) { binary.LittleEndian.PutUint16(b[8:], 2) }},
		{"disk", func(b []byte) { binary.LittleEndian.PutUint16(b[4:], 1) }},
		{"directory_disk", func(b []byte) { binary.LittleEndian.PutUint16(b[6:], 1) }},
	}
	for _, fixture := range fixtures {
		t.Run(fixture.name, func(t *testing.T) {
			data := zipAdmissionWideFixture()
			fixture.change(data[len(data)-22:])
			checkZipAdmissionRefusal(t, data)
		})
	}
}

func checkZipAdmissionRefusal(t *testing.T, data []byte) {
	t.Helper()
	bounds, err := normalize(Limits{})
	must(t, err)
	expectRefusal(t, zipAdmission(bytes.NewReader(data), int64(len(data)), bounds), "")
}

func TestZipAdmissionInvalidWideEnd(t *testing.T) {
	fixtures := []struct {
		name   string
		offset int
	}{
		{"signature", 0}, {"record_length", 4}, {"disk", 16}, {"directory_disk", 20},
		{"disk_count", 24}, {"count", 32}, {"length", 40}, {"offset", 48},
		{"locator_signature", 56}, {"locator_disk", 60}, {"locator_offset", 64}, {"locator_disks", 72},
	}
	for _, fixture := range fixtures {
		t.Run(fixture.name, func(t *testing.T) {
			data := zip64Fixture(false)
			data[len(data)-98+fixture.offset] ^= 1
			checkZipAdmissionRefusal(t, data)
		})
	}
}

func TestZipAdmissionTrailingWideCentralRecords(t *testing.T) {
	fixtures := []struct {
		name string
		data []byte
	}{
		{"sentinels", zip64Fixture(false)},
		{"non_sentinels", zipAdmissionWideFixture()},
	}
	for _, fixture := range fixtures {
		t.Run(fixture.name, func(t *testing.T) {
			wide := len(fixture.data) - 98
			offset := int(binary.LittleEndian.Uint64(fixture.data[wide+48:]))
			extra := bytes.Repeat(fixture.data[offset:wide], 65536)
			data := append(bytes.Clone(fixture.data[:wide]), extra...)
			data = append(data, fixture.data[wide:]...)
			binary.LittleEndian.PutUint64(data[len(data)-34:], uint64(wide+len(extra)))
			checkZipAdmissionRefusal(t, data)
		})
	}
}
