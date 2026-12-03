package gdrive

import "net/http"

// http_DefaultClient returns a client without credentials.
func http_DefaultClient() *http.Client { return &http.Client{} } //nolint:revive // test helper name
