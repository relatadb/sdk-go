package relata_test

import (
	"context"
	"fmt"
	"log"
	"os"

	"github.com/relatadb/sdk-go/v3/relata"
)

// The examples below compile as part of `go test` and render on pkg.go.dev.
// They have no "Output:" line, so they are not run (they need a live server).
// The API key comes from `relata token create` (#7184).

func ExampleNew() {
	client := relata.New("http://localhost:9090", &relata.ClientOptions{
		BearerToken:    os.Getenv("RELATA_API_KEY"),
		DefaultPurpose: "investigation",
	})
	defer client.Close()
}

func ExampleClient_Query() {
	client := relata.New("http://localhost:9090", &relata.ClientOptions{
		BearerToken: os.Getenv("RELATA_API_KEY"),
	})
	defer client.Close()

	result, err := client.Query(context.Background(),
		"SELECT * FROM Person AS OF '2025-01-01' LIMIT 20",
		relata.WithPurpose("investigation"),
	)
	if err != nil {
		log.Fatal(err)
	}
	result.Each(func(row map[string]any) { fmt.Println(row) })
}

func ExampleClient_GraphQL() {
	client := relata.New("http://localhost:9090", &relata.ClientOptions{
		BearerToken:    os.Getenv("RELATA_API_KEY"),
		DefaultPurpose: "investigation", // sent as the x-relata-purpose header
	})
	defer client.Close()

	data, err := client.GraphQL(context.Background(), "{ Person { _pk name } }", nil, "")
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(data)
}

func ExampleIngestClient_Bulk() {
	client := relata.New("http://localhost:9090", &relata.ClientOptions{
		BearerToken:    os.Getenv("RELATA_API_KEY"),
		DefaultPurpose: "onboarding",
	})
	defer client.Close()

	receipt, err := relata.NewIngestClient(client).Bulk(context.Background(), "Person",
		[]map[string]any{{"_pk": "p-1", "name": "Ada"}},
		&relata.BulkOptions{Durability: "sync"}, // WAL-synced before the response
	)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(receipt)
}

func ExampleVectorClient_HybridSearch() {
	client := relata.New("http://localhost:9090", &relata.ClientOptions{
		BearerToken:    os.Getenv("RELATA_API_KEY"),
		DefaultPurpose: "rag",
	})
	defer client.Close()

	rows, err := relata.NewVectorClient(client).HybridSearch(context.Background(),
		"Document", "graph retrieval", &relata.HybridSearchOptions{K: 5})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(len(rows))
}

func ExampleNewMemory() {
	mem, err := relata.NewMemory("http://localhost:9090", "agent-notes",
		&relata.MemoryOptions{BearerToken: os.Getenv("RELATA_API_KEY")})
	if err != nil {
		log.Fatal(err)
	}
	id, err := mem.Add(context.Background(), "Ada prefers email")
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(id)
}
