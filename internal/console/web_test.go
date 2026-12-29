//go:build !api_only

package console

import (
	"net/http/httptest"
	"testing"
)

func TestEmbeddedWeb(t *testing.T) {
	f := setup(t)
	for _, path := range []string{"/", "/app.js", "/app.css"} {
		rec := httptest.NewRecorder()
		f.handler.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != 200 || rec.Body.Len() == 0 || rec.Header().Get("Content-Security-Policy") == "" {
			t.Fatal(path)
		}
	}
}
