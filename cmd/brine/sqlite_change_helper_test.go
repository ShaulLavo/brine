package main

import (
	"github.com/ShaulLavo/brine/internal/host"
	"testing"
)

func TestSQLiteChangeHelperClosedEntrypointKeepsHostEnvironmentClearing(t *testing.T) {
	for _, args := range [][]string{nil, {"--help"}, {"host", "serve"}, {"host", "__sqlite-change-helper-v1"}, {"__sqlite-change-helper-v1", "extra"}} {
		if host.SQLiteChangeHelperRequested(args) {
			t.Fatal("ordinary argv captured", args)
		}
	}
	cleared := false
	marker, length := captureHostEnvironment([]string{"host", "serve"}, func(name string) string {
		if name == "BRINE_AUTHENTICATED" {
			return "deploy"
		}
		return "original"
	}, func() { cleared = true })
	if !cleared || marker != "deploy" || length != len("original") {
		t.Fatal("host serve environment contract changed")
	}
}
