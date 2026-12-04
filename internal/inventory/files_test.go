package inventory

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"testing"

	"github.com/ShaulLavo/brine/internal/target"
)

func TestDiscoverAppsMeasuresDeliveredFiles(t *testing.T) {
	content := `{"port":8787}`
	name := fmt.Sprintf("%x", sha256.Sum256([]byte(content)))
	store := "/home/brine/.local/share/brine/files/relay"
	for _, tc := range []struct {
		label  string
		setup  func(fixtureFS)
		status target.Status
		want   []target.File
	}{
		{"measured", func(f fixtureFS) {
			f.dirs[store] = []fs.DirEntry{fixtureEntry(name), fixtureEntry(".pending.tmp")}
			f.files[store+"/"+name] = content
		}, target.KnownStatus, []target.File{{Name: name, Hash: "sha256:" + name}}},
		{"absent store", func(fixtureFS) {}, target.KnownStatus, []target.File{}},
		{"unreadable directory", func(f fixtureFS) { f.failures[store] = errors.New("denied") }, target.Unknown, nil},
		{"unreadable entry", func(f fixtureFS) {
			f.dirs[store] = []fs.DirEntry{fixtureEntry(name)}
			f.failures[store+"/"+name] = errors.New("denied")
		}, target.Unknown, nil},
	} {
		t.Run(tc.label, func(t *testing.T) {
			f := baseFixture()
			f.files["/etc/passwd"] = "brine:x:1001:1001::/home/brine:/bin/sh\n"
			f.files["/proc/self/status"] = "Uid:\t1001\t1001\t1001\t1001\n"
			tc.setup(f)
			r := fakeRunner{"podman --remote=false secret ls --format {{.ID}} {{.Name}}": "immutable-secret brine.relay.token.v1\n"}
			s := target.Snapshot{Runner: target.Runner{User: target.Known("brine")}, Apps: unknown[[]target.App]()}
			(Collector{FS: f, Runner: r, RunnerUser: "brine"}).discoverApps(context.Background(), &s, "/home/brine", true, nil)
			if s.Apps.Value == nil || len(*s.Apps.Value) != 1 {
				t.Fatalf("apps %+v", s.Apps)
			}
			files := (*s.Apps.Value)[0].Files
			if files == nil || files.Status != tc.status {
				t.Fatalf("files %+v", files)
			}
			if tc.want != nil && (files.Value == nil || fmt.Sprint(*files.Value) != fmt.Sprint(tc.want)) {
				t.Fatalf("files %+v, want %+v", *files.Value, tc.want)
			}
		})
	}
}
