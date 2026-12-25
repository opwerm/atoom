package dynamodb_test

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"

	"atoom.id/store/dynamodb"
)

func TestSettings(t *testing.T) {
	for _, s := range []dynamodb.Settings{{}, {Table: "items", AllowRestore: true, CreateTable: true}} {
		if err := s.Check(); err != nil {
			t.Fatal(err)
		}
	}
	if err := (dynamodb.Settings{Table: "a b"}).Check(); err == nil {
		t.Fatal("a bad table name passed")
	}
	// Without CreateTable, Open calls nothing: there is no endpoint here to call.
	if _, err := dynamodb.Open(context.Background(), aws.Config{Region: "eu-west-1"}, dynamodb.Settings{Table: "items"}, nil); err != nil {
		t.Fatal(err)
	}
}
