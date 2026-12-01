package ci

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

func TestBaseCleanupKeepsAcceptanceTests(t *testing.T) {
	for file, names := range map[string][]string{
		"internal/apply/executor_test.go":                  {"TestSuccessAndDeterministicJournal"},
		"internal/cli/tui_deployment_engine_linux_test.go": {"TestTUIDeploymentEngineParity"},
		"internal/data/engine_test.go":                     {"TestStartupIdentityRequiresSettledOwnedSQLiteBinding"},
		"internal/dispatch/retired_operations_test.go":     {"TestRetiredOperationsRefuseBeforeComposition"},
		"internal/host/sqlite_prepare_linux_test.go":       {"TestSQLitePrepareLiveLTXThenReverifySuccessor"},
		"internal/restore/engine_test.go":                  {"TestSQLiteReceiptRefusesAnotherEngineTag"},
		"internal/restore/engine_golden_test.go":           {"TestSQLiteReceiptEngineGolden"},
		"internal/store/engine_boundary_linux_test.go":     {"TestPersistedSQLiteIdentityRejectsAnEngineTag"},
	} {
		assertTestDeclarations(t, file, names)
	}
}

func assertTestDeclarations(t *testing.T, name string, tests []string) {
	t.Helper()
	path := filepath.Join("..", "..", name)
	file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	declared := make(map[string]bool)
	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil {
			declared[fn.Name.Name] = true
		}
	}
	for _, test := range tests {
		if !declared[test] {
			t.Errorf("%s no longer declares %s", name, test)
		}
	}
}

func TestBaseCleanupRemovedRuntimePaths(t *testing.T) {
	tree := os.DirFS("../..")
	for _, name := range []string{
		"fixtures/spacetimedb-app", "tools/native-engine", "tools/native-reader",
		"tools/spacetime-runtime", "internal/spacetimedb", "internal/nativecapture",
		"internal/nativeevidence", "internal/nativematerial", "internal/datapublish",
		"internal/liverestore", "internal/workspaceobserve", "internal/restic",
		"internal/cdn", "internal/cdnoperator",
	} {
		if _, err := fs.Stat(tree, name); !os.IsNotExist(err) {
			t.Errorf("retired runtime path %s has stat result %v", name, err)
		}
	}
}
