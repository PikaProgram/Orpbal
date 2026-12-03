package target

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/rs/zerolog"

	"Orpbal/internal/tracing"
)

// Structured SQL logging (spec: "setiap eksekusi SQL, termasuk query
// read-only"). Every statement that touches a managed target emits
// sql_start + sql_commit (or sql_error, plus sql_rollback when a
// transaction aborts), carrying the spec attributes: query, parameter,
// durasi, jumlah row, error/SQLSTATE, plus actor, database, and the
// correlation IDs injected via WithActor/WithCorrelation. Statement text
// and parameters stay in logs — never as span or metric labels.

type sqlMetaKey struct{}

// sqlMeta rides on the request context so Target methods can log who ran
// what: the handler injects the authenticated user, the worker injects the
// execution's actor plus job/execution/migration/attempt correlation IDs.
type sqlMeta struct {
	actor  string
	fields []any
}

// WithActor records the acting user ("user:7") for SQL log lines built from ctx.
func WithActor(ctx context.Context, actor string) context.Context {
	meta, _ := ctx.Value(sqlMetaKey{}).(*sqlMeta)
	merged := &sqlMeta{actor: actor}
	if meta != nil {
		merged.fields = append(merged.fields, meta.fields...)
	}
	return context.WithValue(ctx, sqlMetaKey{}, merged)
}

// WithCorrelation appends structured fields (migration_id, execution_id,
// attempt, ...) to every SQL log line built from ctx. Keys must be string
// literals; values are serialized by zerolog as-is.
func WithCorrelation(ctx context.Context, fields map[string]any) context.Context {
	meta, _ := ctx.Value(sqlMetaKey{}).(*sqlMeta)
	if meta == nil {
		meta = &sqlMeta{}
	} else {
		merged := &sqlMeta{actor: meta.actor}
		merged.fields = append(merged.fields, meta.fields...)
		meta = merged
	}
	for key, value := range fields {
		meta.fields = append(meta.fields, key, value)
	}
	return context.WithValue(ctx, sqlMetaKey{}, meta)
}

func metaFrom(ctx context.Context) *sqlMeta {
	meta, _ := ctx.Value(sqlMetaKey{}).(*sqlMeta)
	if meta == nil {
		return &sqlMeta{}
	}
	return meta
}

// event returns the logger for one SQL execution: trace-correlated from ctx
// (trace_id/span_id on every line). Bare Target values (unit tests construct
// struct literals without a logger) carry the zero Logger, which safely
// no-ops every call.
func (t *Target) event(ctx context.Context) zerolog.Logger {
	return tracing.TraceLogger(t.logger, ctx)
}

func (t *Target) meta(ctx context.Context) []any {
	meta := metaFrom(ctx)
	fields := []any{
		"database", t.database,
	}
	if meta.actor != "" {
		fields = append(fields, "actor", meta.actor)
	}
	fields = append(fields, meta.fields...)
	return fields
}

// truncateSQL caps logged statement text so huge templates never flood logs.
func truncateSQL(s string) string {
	if len(s) > 500 {
		return s[:500] + "...[truncated]"
	}
	return s
}

// formatParams renders positional bind parameters for the log: JSON array,
// truncated to keep the line bounded. The LogWriter scrubber still redacts
// credential-looking values.
func formatParams(args []any) string {
	if len(args) == 0 {
		return ""
	}
	blob, err := json.Marshal(args)
	if err != nil {
		parts := make([]string, 0, len(args))
		for _, arg := range args {
			parts = append(parts, fmt.Sprint(arg))
		}
		return truncateSQL(strings.Join(parts, ","))
	}
	return truncateSQL(string(blob))
}
