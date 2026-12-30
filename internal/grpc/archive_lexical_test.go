package grpc

import (
	"context"
	"testing"

	pb "github.com/stek0v/levara/proto/pb"
)

func TestArchiveLexicalGRPC(t *testing.T) {
	client, cleanup := startTestServer(t, 4)
	defer cleanup()
	ctx := context.Background()
	if _, err := client.CreateCollection(ctx, &pb.CreateCollectionReq{Name: "archive"}); err != nil {
		t.Fatal(err)
	}
	_, err := client.BM25Index(ctx, &pb.BM25IndexReq{Collection: "archive", Items: []*pb.IndexItem{
		{Id: "missing", Text: "word", MetadataJson: `{"text":"word","archive_chunk":{"parent_id":"missing","field":"text","part":0,"parts":1,"start_byte":0,"end_byte":4}}`},
		{Id: "legacy", Text: "word text", MetadataJson: `{"text":"word text"}`},
	}})
	if err != nil {
		t.Fatal(err)
	}
	lexical, err := client.BM25Search(ctx, &pb.BM25SearchReq{Collection: "archive", Query: "word", TopK: 1})
	if err != nil || len(lexical.GetResults()) != 1 || lexical.Results[0].Id != "legacy" {
		t.Fatalf("lexical search: %v %v", lexical, err)
	}
	embed := newEmbedStub(t, 4)
	hybrid, err := client.HybridSearch(ctx, &pb.HybridSearchReq{
		Collection: "archive", QueryText: "word", TopK: 1, VectorWeight: 1, Bm25Weight: 1,
		EmbedEndpoint: embed.URL + "/v1/embeddings", EmbedModel: "stub",
	})
	if err != nil || len(hybrid.GetResults()) != 1 || hybrid.Results[0].Id != "legacy" {
		t.Fatalf("hybrid search: %v %v", hybrid, err)
	}
}
