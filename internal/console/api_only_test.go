//go:build api_only

package console

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestStandaloneAPI(t *testing.T) {
	f := setup(t)
	for _, path := range []string{"/", "/index.html", "/app.js", "/app.css"} {
		rec := httptest.NewRecorder()
		f.handler.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("unexpected route %s: %d", path, rec.Code)
		}
	}
	f.login(t, "admin", "admin", "").call(t, "GET", "dashboard", "", 200)
}
