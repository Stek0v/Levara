package embed

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestIsolatedTransport(t *testing.T) {
	peers := make(chan string, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peers <- r.RemoteAddr
		fmt.Fprint(w, `{"embeddings":[[1]]}`)
	}))
	defer server.Close()
	client := NewClient(server.URL, "local", 1, 1).WithoutRedirects().WithPriorityGate(NewPriorityGate(2))
	query := client.AsQuery()
	index := client.WithBackground().WithIsolatedTransport()
	if index.gate != query.gate || index.breaker != query.breaker || index.httpClient.CheckRedirect == nil {
		t.Fatal("lost shared admission, breaker or redirect policy")
	}
	for _, lane := range []*Client{query, index, query, index} {
		if _, err := lane.EmbedSingle(t.Context(), "text"); err != nil {
			t.Fatal(err)
		}
	}
	q, d := <-peers, <-peers
	if q == d || q != <-peers || d != <-peers {
		t.Fatal("expected one persistent connection per lane")
	}
}
