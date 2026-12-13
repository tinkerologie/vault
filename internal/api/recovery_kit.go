package api

import (
	"bytes"
	"io"
	"net/http"

	"github.com/tinkerologie/vault/internal/api/handlers"
)

// serverKeyGuard applies guards only to a POST /recovery/kit that asks for
// vault.key (#784). A kit without the key carries no secret and stays open
// to remote API-key sessions; one with it gets the same local-only access and
// rate limit as GET /settings/server-key. The body is read once, bounded, and
// handed on unchanged.
func serverKeyGuard(guards ...func(http.Handler) http.Handler) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		var guarded http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			next.ServeHTTP(w, r.WithContext(handlers.WithServerKeyRelease(r.Context())))
		})
		for i := len(guards) - 1; i >= 0; i-- {
			guarded = guards[i](guarded)
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(io.LimitReader(r.Body, handlers.MaxRecoveryKitRequestBytes+1))
			if err != nil || len(body) > handlers.MaxRecoveryKitRequestBytes {
				respondJSON(w, http.StatusBadRequest, map[string]string{"error": "request body is too large"})
				return
			}
			req, err := handlers.ParseRecoveryKitRequest(body)
			if err != nil {
				respondJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			if req.IncludeServerKey {
				guarded.ServeHTTP(w, r)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}
