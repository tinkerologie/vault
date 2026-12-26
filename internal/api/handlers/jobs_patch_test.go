package handlers

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/tinkerologie/vault/internal/db"
	jobintake "github.com/tinkerologie/vault/internal/jobs"
)

func TestPatchJobAndPutConflict(t *testing.T) {
	d, err := db.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	job := db.DefaultJob()
	job.Name, job.Encryption, job.Enabled = "nightly", "age", true
	id, err := d.CreateJob(job)
	if err != nil {
		t.Fatal(err)
	}
	h := NewJobHandler(d, nil, nil, jobintake.New(d, nil, nil, nil, nil))
	r := chi.NewRouter()
	r.Patch("/jobs/{id}", h.Patch)
	r.Put("/jobs/{id}", h.Update)
	call := func(method, target, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(method, target, strings.NewReader(body)))
		return w
	}
	url := "/jobs/" + strconv.FormatInt(id, 10)

	if w := call(http.MethodPatch, url, `{"enabled":false}`); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"encryption":"age"`) {
		t.Fatalf("PATCH = %d %s", w.Code, w.Body)
	}
	if got, _ := d.GetJob(id); got.Enabled || got.Name != "nightly" {
		t.Fatalf("saved = %+v", got)
	}
	for body, want := range map[string]int{
		`{"schedule":"0 1 * * *"}`: http.StatusBadRequest,
		`{}`:                       http.StatusBadRequest,
		`{"name":""}`:              http.StatusBadRequest,
	} {
		if w := call(http.MethodPatch, url, body); w.Code != want {
			t.Errorf("PATCH %s = %d, want %d", body, w.Code, want)
		}
	}
	if w := call(http.MethodPatch, "/jobs/999", `{"enabled":true}`); w.Code != http.StatusNotFound {
		t.Errorf("PATCH missing Job = %d", w.Code)
	}

	old := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	if w := call(http.MethodPut, url, `{"name":"older copy","if_updated_at":"`+old+`"}`); w.Code != http.StatusConflict {
		t.Errorf("PUT of an older copy = %d %s, want 409", w.Code, w.Body)
	}
	saved, _ := d.GetJob(id)
	if w := call(http.MethodPut, url, `{"name":"current copy","if_updated_at":"`+saved.UpdatedAt.Format(time.RFC3339)+`"}`); w.Code != http.StatusOK {
		t.Errorf("PUT of the current copy = %d %s", w.Code, w.Body)
	}
}
