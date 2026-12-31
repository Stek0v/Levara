package embed

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestTransportBody(t *testing.T) {
	const payload = `{"embeddings":[[1]]}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/chunked":
			w.(http.Flusher).Flush()
		case "/large":
			fmt.Fprint(w, strings.Repeat(" ", 65537))
		case "/truncated":
			w.Header().Set("Content-Length", "100")
		case "/error":
			http.Error(w, strings.Repeat("x", 8192)+"unexpected tail", http.StatusServiceUnavailable)
			return
		}
		fmt.Fprint(w, payload)
	}))
	defer server.Close()
	for _, path := range []string{"/", "/chunked", "/large", "/truncated", "/error"} {
		client := NewClient(server.URL+path, "local", 1, 1)
		v, err := client.EmbedSingle(t.Context(), "text")
		if path == "/truncated" || path == "/error" {
			if !errors.Is(err, errProviderFailure) || strings.Contains(err.Error(), "unexpected tail") {
				t.Fatalf("%s: expected bounded provider error", path)
			}
		} else if err != nil || len(v) != 1 || v[0] != 1 {
			t.Fatalf("%s: got %v, %v", path, v, err)
		}
	}
}
