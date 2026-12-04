package target

import (
	"strings"
	"testing"
)

func TestValidFilesRefusesContradictoryEntries(t *testing.T) {
	name, hash := strings.Repeat("a", 64), "sha256:"+strings.Repeat("b", 64)
	for label, tc := range map[string]struct {
		file  File
		valid bool
	}{
		"sealed":                {File{Name: name, Hash: hash, Sealed: true}, true},
		"unsealed":              {File{Name: name}, true},
		"unreadable":            {File{Name: name, Unreadable: true}, true},
		"sealed and unreadable": {File{Name: name, Hash: hash, Sealed: true, Unreadable: true}, false},
		"sealed without hash":   {File{Name: name, Sealed: true}, false},
		"unsealed with hash":    {File{Name: name, Hash: hash}, false},
		"unreadable with hash":  {File{Name: name, Hash: hash, Unreadable: true}, false},
	} {
		if err := validFiles([]File{tc.file}); (err == nil) != tc.valid {
			t.Fatalf("%s: valid %v, error %v", label, tc.valid, err)
		}
	}
}
