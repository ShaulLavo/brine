// The smoke fixture app. Every path answers with the build's version and the
// FIXTURE_MESSAGE environment value, so a probe can tell which image and which
// configuration a release is serving. When Brine injects a database, the app
// opens it the way docs/using-a-database.md asks, answers with the row count,
// and POST adds one row.
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"

	_ "modernc.org/sqlite"
)

var version = "dev"

type reply struct {
	Version string `json:"version"`
	Message string `json:"message"`
	Notes   *int64 `json:"notes,omitempty"`
}

func main() {
	db, err := openDatabase(context.Background())
	if err != nil {
		log.Fatal(err)
	}
	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		handleRequest(w, r, db)
	})
	log.Fatal(http.ListenAndServe(":8080", nil)) // #nosec G114 -- Disposable smoke fixture.
}

func handleRequest(w http.ResponseWriter, r *http.Request, db *sql.DB) {
	answer := reply{Version: version, Message: os.Getenv("FIXTURE_MESSAGE")}
	if db != nil {
		count, err := notes(r.Context(), db, r.Method == http.MethodPost)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		answer.Notes = &count
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(answer)
}

// openDatabase returns nil for a stateless release. It refuses a missing file,
// a non-WAL journal or a marker the release does not accept.
func openDatabase(ctx context.Context) (*sql.DB, error) {
	path := os.Getenv("BRINE_DB_MAIN_PATH")
	if path == "" {
		return nil, nil
	}
	u := url.URL{Scheme: "file", Path: path, RawQuery: "mode=rw&_pragma=busy_timeout%285000%29"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	var mode, marker string
	if err = db.QueryRowContext(ctx, "PRAGMA journal_mode=WAL").Scan(&mode); err != nil {
		return nil, err
	}
	if mode != "wal" {
		return nil, errors.New("WAL is required")
	}
	if err = db.QueryRowContext(ctx, "SELECT marker FROM brine_schema_marker WHERE id = 1").Scan(&marker); err != nil {
		return nil, err
	}
	if !slices.Contains(strings.Split(os.Getenv("BRINE_DB_MAIN_ACCEPTS"), ","), marker) {
		return nil, errors.New("unsupported database schema")
	}
	return db, nil
}

func notes(ctx context.Context, db *sql.DB, add bool) (int64, error) {
	if add {
		if _, err := db.ExecContext(ctx, "INSERT INTO notes (body) VALUES ('smoke')"); err != nil {
			return 0, err
		}
	}
	var count int64
	err := db.QueryRowContext(ctx, "SELECT count(*) FROM notes").Scan(&count)
	return count, err
}
