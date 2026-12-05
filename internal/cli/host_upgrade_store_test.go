package cli

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestHostUpgradeStoreStagesThroughItsDependency(t *testing.T) {
	staged := 0
	var out bytes.Buffer
	deps := Dependencies{Context: context.Background(), Stdin: strings.NewReader(""), Stdout: &out, Stderr: &bytes.Buffer{}, Version: "fixture",
		HostStageUpgradeStore: func(context.Context) error { staged++; return nil }}
	if err := Execute(deps, []string{"host", "upgrade-store", "--json"}); err != nil {
		t.Fatal(err, out.String())
	}
	if staged != 1 || !strings.Contains(out.String(), `"ok":true`) {
		t.Fatal(staged, out.String())
	}
}
