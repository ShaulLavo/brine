// The smoke fixture app. Every path answers with the build's version and the
// FIXTURE_MESSAGE environment value, so a probe can tell which image and which
// configuration a release is serving.
package main

import (
	"encoding/json"
	"net/http"
	"os"
)

var version = "dev"

func main() {
	http.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"version": version, "message": os.Getenv("FIXTURE_MESSAGE")})
	})
	_ = http.ListenAndServe(":8080", nil)
}
