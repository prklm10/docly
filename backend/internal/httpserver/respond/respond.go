// Package respond provides the JSON response helpers shared by the API's
// HTTP handlers (documents, qa, and httpserver's own not-found/method-not-
// allowed handlers), so each package doesn't redefine the same
// writeJSON/writeJSONError/errorResponse logic. It lives under
// backend/internal/httpserver/ as a separate package (rather than directly
// in package httpserver) so that documents and qa can import it without
// creating an import cycle: package httpserver already imports both
// documents and qa (see router.go) to wire up their handlers, so those
// packages cannot import httpserver itself.
package respond

import (
	"encoding/json"
	"net/http"
)

// ErrorResponse is the JSON error body shape used consistently across the
// API: {"error": "..."}.
type ErrorResponse struct {
	Error string `json:"error"`
}

// WriteJSON writes v as a JSON response body with the given HTTP status code
// and a Content-Type: application/json header.
func WriteJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// WriteJSONError writes err's message as a JSON error response body
// ({"error": "..."}) with the given HTTP status code.
func WriteJSONError(w http.ResponseWriter, status int, err error) {
	WriteJSON(w, status, ErrorResponse{Error: err.Error()})
}
