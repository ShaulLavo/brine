package dropartifact

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"hash"
	"sort"
)

func (s *extraction) tree() Tree {
	sort.Slice(s.files, func(i, j int) bool { return s.files[i].Path < s.files[j].Path })
	h := sha256.New()
	_, _ = h.Write([]byte("brine-drop-tree-v1\x00"))
	for _, file := range s.files {
		hashFile(h, file)
	}
	return Tree{Files: s.files, InputBytes: s.input, ExpandedBytes: s.expanded, Digest: "sha256:" + hex.EncodeToString(h.Sum(nil)), Index: s.index, Directories: len(s.dirs) - 1, Depth: s.depth, PathBytes: s.pathBytes}
}
func hashFile(h hash.Hash, file File) {
	var number [8]byte
	binary.BigEndian.PutUint64(number[:], uint64(len(file.Path)))
	_, _ = h.Write(number[:])
	_, _ = h.Write([]byte(file.Path))
	_ = binary.Write(h, binary.BigEndian, file.Size)
	digest, _ := hex.DecodeString(file.SHA256)
	_, _ = h.Write(digest)
}
