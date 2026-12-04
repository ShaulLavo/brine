package apps

import (
	"crypto/sha256"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ShaulLavo/brine/internal/policy"
	"github.com/ShaulLavo/brine/internal/target"
)

func TestStatusReportsDeliveredFileDrift(t *testing.T) {
	content := []byte(`{"port":8787}`)
	file := policy.File{Path: "/etc/app.json", SHA256: fmt.Sprintf("sha256:%x", sha256.Sum256(content)), Content: content}
	name := strings.TrimPrefix(file.SHA256, "sha256:")
	retained := strings.Repeat("d", 64)
	for _, tc := range []struct {
		name     string
		observed *target.Observation[[]target.File]
		state    string
		fields   []string
	}{
		{"present with retained previous", new(target.Known([]target.File{{Name: name, Hash: file.SHA256, Sealed: true}, {Name: retained, Hash: "sha256:" + retained}})), "in_sync", []string{}},
		{"unsealed", new(target.Known([]target.File{{Name: name}})), "drifted", []string{"files"}},
		{"bad unrelated entry", new(target.Known([]target.File{{Name: name, Hash: file.SHA256, Sealed: true}, {Name: retained}, {Name: strings.Repeat("c", 64), Unreadable: true}})), "in_sync", []string{}},
		{"unreadable required entry", new(target.Known([]target.File{{Name: name, Unreadable: true}})), "unknown", []string{}},
		{"missing", new(target.Known([]target.File{})), "drifted", []string{"files"}},
		{"changed", new(target.Known([]target.File{{Name: name, Hash: "sha256:" + strings.Repeat("e", 64), Sealed: true}})), "drifted", []string{"files"}},
		{"unknown", new(target.Observation[[]target.File]{Status: target.Unknown}), "unknown", []string{}},
		{"unobserved", nil, "unknown", []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service, store, snap := fixture(t)
			store.state.Releases[0].Desired.Files = []policy.File{file}
			(*snap.Apps.Value)[0].Files = tc.observed
			service.Inventory = inventory{snap}
			got, err := service.Status(t.Context(), "hello")
			if err != nil {
				t.Fatal(err)
			}
			drift := got.Apps[0].Drift
			if drift.State != tc.state || !slices.Equal(drift.Fields, tc.fields) {
				t.Fatalf("drift %+v", drift)
			}
		})
	}
	service, _, snap := fixture(t)
	(*snap.Apps.Value)[0].Files = nil
	service.Inventory = inventory{snap}
	if got, err := service.Status(t.Context(), "hello"); err != nil || got.Apps[0].Drift.State != "in_sync" {
		t.Fatalf("an app without files needs no file observation: %+v %v", got, err)
	}
}

// Proven drift of one required entry is reported even when another required
// entry cannot be read.
func TestFileDriftIsProvenPerEntry(t *testing.T) {
	a := policy.File{Path: "/etc/a", SHA256: "sha256:" + strings.Repeat("a", 64)}
	b := policy.File{Path: "/etc/b", SHA256: "sha256:" + strings.Repeat("b", 64)}
	unreadable := target.File{Name: strings.Repeat("b", 64), Unreadable: true}
	for name, tc := range map[string]struct {
		observed            []target.File
		observable, present bool
	}{
		"missing beside unreadable":  {[]target.File{unreadable}, true, false},
		"unsealed beside unreadable": {[]target.File{{Name: strings.Repeat("a", 64)}, unreadable}, true, false},
		"only unreadable":            {[]target.File{{Name: strings.Repeat("a", 64), Hash: a.SHA256, Sealed: true}, unreadable}, false, false},
	} {
		if observable, present := filesPresent(tc.observed, []policy.File{a, b}); observable != tc.observable || present != tc.present {
			t.Fatalf("%s: observable %v present %v", name, observable, present)
		}
	}
}
