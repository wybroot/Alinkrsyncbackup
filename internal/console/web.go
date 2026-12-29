//go:build !api_only

package console

import (
	"embed"
	"io/fs"
	"net/http"
)

//go:embed web/*
var web embed.FS

func registerWeb(mux *http.ServeMux) {
	files, _ := fs.Sub(web, "web")
	mux.Handle("GET /", http.FileServerFS(files))
}
