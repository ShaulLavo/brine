package cli

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/ShaulLavo/brine/internal/result"
	"github.com/ShaulLavo/brine/internal/store"
)

func initStoreDeps(undo func(context.Context, store.BootstrapProof) error) Dependencies {
	return Dependencies{
		Context: context.Background(), Stdin: strings.NewReader(""), Stdout: io.Discard, Stderr: io.Discard,
		Version: "test", HostUID: func() int { return 1 },
		HostInitializeStore: func(context.Context, bool) error { return nil },
		HostInspectStore:    func(context.Context) (*store.BootstrapProof, error) { return nil, nil },
		HostUndoStore:       undo,
	}
}

func TestHostInitStoreUndoProofAcceptsEncodedProof(t *testing.T) {
	files := [3]store.BootstrapFile{{Device: 1, Inode: 2}, {Device: 1, Inode: 3}, {Device: 1, Inode: 4}}
	for _, want := range []store.BootstrapProof{{Files: files}, {Files: files, Partial: true}, {Generation: 7, Revision: 9, Files: files}} {
		raw, err := store.EncodeBootstrapProof(want)
		if err != nil {
			t.Fatal(err)
		}
		var got *store.BootstrapProof
		deps := initStoreDeps(func(_ context.Context, proof store.BootstrapProof) error {
			got = &proof
			return nil
		})
		if err := Execute(deps, []string{"host", "init-store", "--undo-proof", string(raw)}); err != nil {
			t.Fatalf("proof %s refused: %v", raw, err)
		}
		if got == nil || *got != want {
			t.Fatalf("proof %s decoded as %+v", raw, got)
		}
	}
}

func TestHostInitStoreUndoProofRefusesNonCanonicalShapes(t *testing.T) {
	canonical, err := store.EncodeBootstrapProof(store.BootstrapProof{})
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(canonical, &fields); err != nil {
		t.Fatal(err)
	}
	delete(fields, "partial")
	withoutPartial, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{"", string(withoutPartial), " " + string(canonical), string(canonical) + "\n", `{"generation":0,"revision":0,"files":[],"partial":false}`} {
		deps := initStoreDeps(func(context.Context, store.BootstrapProof) error {
			t.Fatalf("undo ran for %q", raw)
			return nil
		})
		if err := Execute(deps, []string{"host", "init-store", "--undo-proof", raw}); result.ExitCode(err) != result.ExitCode(result.New(result.InvalidUsage, nil)) {
			t.Fatalf("proof %q: %v", raw, err)
		}
	}
}
