//go:build api_only

package console

import "net/http"

// In split deployments only the frontend image ships the console assets.
func registerWeb(*http.ServeMux) {}
