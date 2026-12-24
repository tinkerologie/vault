package storage

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

// A storage scan tells "no manifest here" from "the manifest cannot be read" by
// IsNotExist, so every adapter's Read must report a missing object that way.
func TestReadReportsAMissingObject(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		code string
		want bool
	}{
		{"NoSuchKey", true},
		{"NoSuchBucket", false},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusNotFound)
			_, _ = fmt.Fprintf(w, `<?xml version="1.0"?><Error><Code>%s</Code><Message>gone</Message></Error>`, tc.code)
		}))
		defer srv.Close()
		a, err := NewS3Adapter(S3Config{Bucket: "b", Region: "us-east-1", AccessKey: "AK", SecretKey: "SK", Endpoint: srv.URL, ForcePathStyle: true})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := a.Read("job/run/manifest.json"); err == nil || IsNotExist(err) != tc.want {
			t.Errorf("S3 %s: IsNotExist(%v) = %v, want %v", tc.code, err, IsNotExist(err), tc.want)
		}
	}

	dav, _, cleanup := newTestWebDAVAdapter(t, WebDAVConfig{})
	defer cleanup()
	if _, err := dav.Read("job/run/manifest.json"); !IsNotExist(err) {
		t.Errorf("WebDAV: IsNotExist(%v) = false", err)
	}
}
