package target

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/go-sql-driver/mysql"
	"github.com/lib/pq"
)

func TestSQLStateExtractsDriverClasses(t *testing.T) {
	pqErr := &pq.Error{Code: "42P01", Message: "relation does not exist"}
	wrapped := fmt.Errorf("execute query: %w", pqErr)
	if got := SQLState(wrapped); got != "42P01" {
		t.Fatalf("SQLState(pq) = %q, want 42P01", got)
	}

	myErr := &mysql.MySQLError{Number: 1146, SQLState: [5]byte{'4', '2', 'S', '0', '2'}}
	if got := SQLState(fmt.Errorf("wrap: %w", myErr)); got != "42S02" {
		t.Fatalf("SQLState(mysql) = %q, want 42S02", got)
	}

	bare := &mysql.MySQLError{Number: 1064}
	if got := SQLState(bare); got != "1064" {
		t.Fatalf("SQLState(mysql no state) = %q, want 1064", got)
	}

	if got := SQLState(errors.New("plain")); got != "" {
		t.Fatalf("SQLState(plain) = %q, want empty", got)
	}
	if got := SQLState(nil); got != "" {
		t.Fatalf("SQLState(nil) = %q, want empty", got)
	}
}

func TestContextMetaCarriesActorAndCorrelation(t *testing.T) {
	ctx := WithActor(context.Background(), "user:7")
	if got := metaFrom(ctx).actor; got != "user:7" {
		t.Fatalf("actor = %q, want user:7", got)
	}

	// Correlation merges over an existing actor and degrades to defaults on
	// bare contexts.
	ctx = WithCorrelation(ctx, map[string]any{"execution_id": 42, "attempt": 2})
	meta := metaFrom(ctx)
	if meta.actor != "user:7" {
		t.Fatalf("actor lost after correlation: %q", meta.actor)
	}
	fields := meta.fields
	if len(fields) != 4 {
		t.Fatalf("correlation fields = %v, want 2 key/value pairs", fields)
	}

	bare := metaFrom(context.Background())
	if bare.actor != "" || len(bare.fields) != 0 {
		t.Fatalf("bare meta = %+v, want defaults", bare)
	}
}

func TestFormatParamsTruncatesAndRedactsNothing(t *testing.T) {
	if got := formatParams(nil); got != "" {
		t.Fatalf("formatParams(nil) = %q, want empty", got)
	}
	if got := formatParams([]any{"a", 2, nil}); got != `["a",2,null]` {
		t.Fatalf("formatParams = %q, want JSON array", got)
	}
	long := make([]any, 200)
	for i := range long {
		long[i] = "0123456789"
	}
	got := formatParams(long)
	if len(got) > 600 || got[len(got)-len("[truncated]"):] != "[truncated]" {
		t.Fatalf("formatParams truncation broken: len=%d tail=%q", len(got), got[len(got)-20:])
	}
}

func TestTruncateSQLBoundsStatementText(t *testing.T) {
	long := make([]byte, 1000)
	for i := range long {
		long[i] = 'x'
	}
	got := truncateSQL(string(long))
	if len(got) != 500+len("...[truncated]") {
		t.Fatalf("truncateSQL len = %d, want capped", len(got))
	}
	if truncateSQL("short") != "short" {
		t.Fatalf("truncateSQL altered a short statement")
	}
}
