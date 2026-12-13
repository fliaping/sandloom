package httpapi

import (
	_ "embed"
	"net/http"
)

//go:embed console.html
var consoleHTML []byte

func handleConsole(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(consoleHTML)
}
