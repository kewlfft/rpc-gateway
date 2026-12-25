package errors

import (
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"log/slog"
	"net/http"
	"strings"
)

// WriteJSONRPCError writes an error response in JSON-RPC format and logs the error.
// It must only be called before anything has been written to w.
// bodyBytes is used to extract the request ID from the JSON-RPC request
// providerDetails is optional diagnostic information about provider status
func WriteJSONRPCError(w http.ResponseWriter, r *http.Request, message string, status int, bodyBytes []byte, providerDetails ...string) {
	var requestID jsontext.Value // raw: a float64 would round large ids

	// Extract request ID from body bytes if provided
	if len(bodyBytes) > 0 {
		var req struct {
			JSONRPC jsontext.Value `json:"jsonrpc"`
			ID      jsontext.Value `json:"id"`
		}
		if jsonv2.Unmarshal(bodyBytes, &req, jsontext.AllowDuplicateNames(true)) == nil && req.JSONRPC != nil {
			// Of the types JSON-RPC allows; an object could fail to be written back
			if k := req.ID.Kind(); k == '"' || k == '0' {
				requestID = req.ID
			}
		}
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)

	_ = jsonv2.MarshalWrite(w, map[string]any{
		"jsonrpc": "2.0",
		"id":      requestID,
		"error": map[string]any{
			"code":    -32000,
			"message": message,
		},
	})

	// Log the error with relevant context. The gateway trims the path of r.URL
	path, _, _ := strings.Cut(r.RequestURI, "?")
	logAttrs := []any{
		"message", message,
		"status", status,
		"method", r.Method,
		"path", path,
		"request_id", string(requestID),
		"remote_addr", r.RemoteAddr,
	}
	if len(providerDetails) > 0 {
		logAttrs = append(logAttrs, "providers", providerDetails)
	}
	slog.Error("JSON-RPC error response", logAttrs...)
}
