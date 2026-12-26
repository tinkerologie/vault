package api

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestCompressResponses covers #1026: text is compressed when the client
// accepts it, and everything that must keep its bytes passes unchanged.
func TestCompressResponses(t *testing.T) {
	body := strings.Repeat(`{"status":"completed"}`, 500)
	cases := []struct {
		name, contentType, accept, byteRange string
		want                                 bool
	}{
		{"JSON", "application/json", "gzip, deflate, br", "", true},
		{"script", "text/javascript; charset=utf-8", "gzip", "", true},
		{"client without gzip", "application/json", "", "", false},
		{"ZIP download", "application/zip", "gzip", "", false},
		{"file download", "application/octet-stream", "gzip", "", false},
		{"event stream", "text/event-stream", "gzip", "", false},
		{"partial request", "text/javascript", "gzip", "bytes=0-9", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// The deadline extension must still reach the connection.
			h := CompressResponses(ExtendWriteDeadline(time.Minute)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if err := http.NewResponseController(w).SetWriteDeadline(time.Now().Add(time.Minute)); err != nil {
					t.Errorf("SetWriteDeadline: %v", err)
				}
				w.Header().Set("Content-Type", tc.contentType)
				_, _ = io.WriteString(w, body)
			})))
			srv := httptest.NewServer(h)
			defer srv.Close()
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Accept-Encoding", tc.accept)
			if tc.byteRange != "" {
				req.Header.Set("Range", tc.byteRange)
			}
			res, err := srv.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			if got := res.Header.Get("Content-Encoding") == "gzip"; got != tc.want {
				t.Fatalf("compressed = %v, want %v", got, tc.want)
			}
			var r io.Reader = res.Body
			if tc.want {
				if r, err = gzip.NewReader(res.Body); err != nil {
					t.Fatal(err)
				}
			}
			if got, err := io.ReadAll(r); err != nil || string(got) != body {
				t.Errorf("body = %d bytes, %v; want the original %d", len(got), err, len(body))
			}
		})
	}
}
