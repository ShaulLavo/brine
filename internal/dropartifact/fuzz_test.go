//go:build linux

package dropartifact

import (
	"bytes"
	"testing"
)

func FuzzTar(f *testing.F) {
	f.Add(archiveBytes(f, Tar, []fixtureEntry{{"index.html", "hello", 0}}))
	f.Add(archiveBytes(f, Tar, []fixtureEntry{{"../outside", "refuse", 0}}))
	f.Add([]byte("broken tar"))
	f.Fuzz(func(t *testing.T, data []byte) { fuzzExtraction(t, data, Tar) })
}
func FuzzZip(f *testing.F) {
	f.Add(archiveBytes(f, Zip, []fixtureEntry{{"index.html", "hello", 0}}))
	f.Add(archiveBytes(f, Zip, []fixtureEntry{{".env", "refuse", 0}}))
	f.Add([]byte("PK\x03\x04"))
	f.Fuzz(func(t *testing.T, data []byte) { fuzzExtraction(t, data, Zip) })
}
func fuzzExtraction(t *testing.T, data []byte, format Format) {
	if len(data) > 32<<10 {
		t.Skip("bounded fuzz input")
	}
	root, _ := staging(t)
	_, err := Extract(t.Context(), bytes.NewReader(data), int64(len(data)), format, "", root, Limits{InputBytes: 32 << 10, ExpandedBytes: 4096, FileBytes: 2048, Files: 16, Depth: 4, PathBytes: 128})
	if err == nil {
		return
	}
	expectRefusal(t, err, "")
}
