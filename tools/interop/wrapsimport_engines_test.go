package interop

// The import over the engines that run in a container: PostgreSQL (ATOOM_POSTGRES_DSN) and DynamoDB Local (ATOOM_DYNAMODB_ENDPOINT),
// which tools/scripts/conformance-store.sh starts. Without the variable the test skips and says so; ATOOM_REQUIRE_POSTGRES and
// ATOOM_REQUIRE_DYNAMODB_LOCAL turn the skip into a failure. store/rqlite is a program of the Rust workspace and is not run here.

import (
	"context"
	"fmt"
	"os"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsdynamodb "github.com/aws/aws-sdk-go-v2/service/dynamodb"

	"atoom.id/store/dynamodb"
	"atoom.id/store/gen/atoom/store/v1alpha1/storev1alpha1connect"
	"atoom.id/store/postgres"
)

var engineSeq atomic.Int64

func engineName() string {
	return fmt.Sprintf("atoom_wraps_%d_%d", os.Getpid(), engineSeq.Add(1))
}

func engineValue(t *testing.T, variable, required string) string {
	t.Helper()
	v := os.Getenv(variable)
	if v == "" {
		if os.Getenv(required) != "" {
			t.Fatalf("%s is not set and %s is", variable, required)
		}
		t.Skipf("SKIP: %s is not set", variable)
	}
	return v
}

// postgresItems is a store of its own, a schema that is dropped at the end.
func postgresItems(t *testing.T) storev1alpha1connect.ItemServiceClient {
	t.Helper()
	ctx := context.Background()
	pool, err := postgres.Open(ctx, postgres.Settings{DSN: engineValue(t, "ATOOM_POSTGRES_DSN", "ATOOM_REQUIRE_POSTGRES")})
	if err != nil {
		t.Fatal(err)
	}
	schema := engineName()
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DROP SCHEMA IF EXISTS "`+schema+`" CASCADE`)
		pool.Close()
	})
	if err := postgres.EnsureSchema(ctx, pool, schema); err != nil {
		t.Fatal(err)
	}
	svc, err := postgres.New(postgres.Options{Pool: pool, Schema: schema})
	if err != nil {
		t.Fatal(err)
	}
	return itemClient(t, svc)
}

// dynamodbItems is a store of its own, a table of DynamoDB Local that is deleted at the end.
func dynamodbItems(t *testing.T) storev1alpha1connect.ItemServiceClient {
	t.Helper()
	endpoint := engineValue(t, "ATOOM_DYNAMODB_ENDPOINT", "ATOOM_REQUIRE_DYNAMODB_LOCAL")
	api := awsdynamodb.New(awsdynamodb.Options{
		Region:       "us-east-1",
		BaseEndpoint: aws.String(endpoint),
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: "local", SecretAccessKey: "local"}, nil
		}),
	})
	table := engineName()
	ctx := context.Background()
	if err := dynamodb.EnsureTable(ctx, api, table); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = api.DeleteTable(context.Background(), &awsdynamodb.DeleteTableInput{TableName: aws.String(table)})
	})
	svc, err := dynamodb.New(dynamodb.Options{DynamoDB: api, Table: table})
	if err != nil {
		t.Fatal(err)
	}
	return itemClient(t, svc)
}

// overEngine holds an engine to what the import needs of it: the conditions and the size of its transactions, and its pages.
func overEngine(t *testing.T, target func(*testing.T) storev1alpha1connect.ItemServiceClient) {
	target(t) // skips here when the engine is not there
	t.Run("restore", func(t *testing.T) { restoreCourse(t, target) })
	// 620 data keys of two wraps and three marks: more than two pages of 500 items.
	large := newSource(t, 620, keysOfTests(t)...)
	t.Run("import, lost answer and abort", func(t *testing.T) {
		items := target(t)
		f := large.read(t)
		_, err := doImport(&hooked{ItemServiceClient: items, lose: 7}, f)
		if err == nil {
			t.Fatal("the answer was not lost")
		}
		there := len(withoutMarker(t, items))
		report, err := doImport(items, f)
		if err != nil || there < 600 || report.WrapsThere+report.MarksThere != uint64(there) || report.Wraps+report.WrapsThere != 1240 {
			t.Fatalf("%d there, report %+v, %v", there, report, err)
		}
		holds(t, items, large.items)
		items = target(t)
		partial(t, items, f)
		if _, err := doAbort(items, f); err != nil {
			t.Fatal(err)
		}
		holds(t, items, map[string]string{})
	})
	// 99 wraps of one data key and the condition on the fence item: the most one transaction of the strictest driver takes.
	t.Run("99 recipients", func(t *testing.T) {
		s := newSource(t, 3, manyKeys(t, 99)...)
		items := target(t)
		if _, err := doImport(items, s.read(t)); err != nil {
			t.Fatal(err)
		}
		holds(t, items, s.items)
		items = target(t)
		partial(t, items, s.read(t))
		if _, err := doAbort(items, s.read(t)); err != nil {
			t.Fatal(err)
		}
		holds(t, items, map[string]string{})
	})
	small := newSource(t, 100, keysOfTests(t)...)
	t.Run("stopped", func(t *testing.T) { importStops(t, target, small) })
	t.Run("full store", func(t *testing.T) { fullStops(t, target, small) })
	t.Run("abort stopped", func(t *testing.T) { abortStops(t, target, small) })
	t.Run("late calls", func(t *testing.T) { lateCallsOver(t, target) })
}

func TestWrapsImportOverPostgres(t *testing.T) { overEngine(t, postgresItems) }

func TestWrapsImportOverDynamoDB(t *testing.T) { overEngine(t, dynamodbItems) }
