package handlers

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/tinkerologie/vault/internal/db"
)

type googleFunc func(form url.Values) (int, string)

func (f googleFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	_ = r.ParseForm()
	code, body := f(r.PostForm)
	return &http.Response{StatusCode: code, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func TestGDriveSignInHandlers(t *testing.T) {
	var form url.Values
	code, answer := 200, ""
	gdriveAuthClient = &http.Client{Transport: googleFunc(func(f url.Values) (int, string) { form = f; return code, answer })}
	t.Cleanup(func() { gdriveAuthClient = nil })

	d := newTestDB(t)
	h := newTestStorageHandler(d, nil, nil)
	id, err := d.CreateStorageDestination(db.StorageDestination{Name: "drive", Type: "gdrive", Config: `{"client_id":"id","client_secret":"stored","refresh_token":"old"}`})
	if err != nil {
		t.Fatal(err)
	}
	post := func(handler http.HandlerFunc, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		handler(w, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body)))
		return w
	}
	const config = `"type":"gdrive","config":"{\"client_id\":\"id\",\"client_secret\":\"typed\"}"`

	answer = `{"device_code":"dev","user_code":"ABCD","verification_url":"https://www.google.com/device","expires_in":1800,"interval":5}`
	if w := post(h.GDriveConnect, `{`+config+`}`); w.Code != 200 || !strings.Contains(w.Body.String(), `"user_code":"ABCD"`) {
		t.Fatalf("connect = %d %s", w.Code, w.Body)
	}

	// While editing, the masked secret means the stored one.
	code, answer = 200, `{"refresh_token":"new","scope":"https://www.googleapis.com/auth/drive.file"}`
	masked := `{"id":` + strconv.FormatInt(id, 10) + `,"device_code":"dev","type":"gdrive","config":"{\"client_id\":\"id\",\"client_secret\":\"••••••••\"}"}`
	w := post(h.GDrivePoll, masked)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"refresh_token":"new"`) || w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("poll = %d %s %v", w.Code, w.Body, w.Header())
	}
	if form.Get("client_secret") != "stored" || form.Get("device_code") != "dev" {
		t.Errorf("Google got %v", form)
	}
	// Another client must not get the stored secret.
	form = nil
	if w := post(h.GDrivePoll, strings.Replace(masked, `\"id\"`, `\"other\"`, 1)); w.Code != 400 || form != nil {
		t.Errorf("poll with another client = %d %s, Google got %v", w.Code, w.Body, form)
	}

	code, answer = 428, `{"error":"authorization_pending"}`
	if w := post(h.GDrivePoll, `{"device_code":"dev",`+config+`}`); w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"status":"pending"}` {
		t.Errorf("pending = %d %s", w.Code, w.Body)
	}
	code, answer = 401, `{"error":"invalid_client"}`
	for name, handler := range map[string]http.HandlerFunc{"connect": h.GDriveConnect, "poll": h.GDrivePoll} {
		if w := post(handler, `{"device_code":"dev",`+config+`}`); w.Code != 502 {
			t.Errorf("%s refused by Google = %d %s", name, w.Code, w.Body)
		}
		for _, body := range []string{`{`, `{"type":"s3","config":"{}"}`, `{"type":"gdrive","config":"[]"}`, `{"type":"gdrive","config":"{}"}`} {
			if w := post(handler, body); w.Code != 400 {
				t.Errorf("%s(%s) = %d %s", name, body, w.Code, w.Body)
			}
		}
	}
	if w := post(h.GDrivePoll, `{`+config+`}`); w.Code != 400 {
		t.Errorf("poll without a code = %d", w.Code)
	}
	w = httptest.NewRecorder()
	h.GDriveStatus(w, httptest.NewRequest(http.MethodGet, "/", nil))
	if strings.TrimSpace(w.Body.String()) != `{"built_in_client":false}` {
		t.Errorf("status = %s", w.Body)
	}
}
