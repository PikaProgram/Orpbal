package schema

import (
	"time"

	"entgo.io/ent"
	"entgo.io/ent/schema/edge"
	"entgo.io/ent/schema/field"
	"entgo.io/ent/schema/index"
)

// MigrationBatch records one committed row range of a batch execution. The
// stored scope is what makes reverse-order, resumable per-batch compensation
// possible without re-parsing the original template.
type MigrationBatch struct {
	ent.Schema
}

func (MigrationBatch) Fields() []ent.Field {
	return []ent.Field{
		field.Int("execution_id").
			Positive().
			Comment("FK to migration_execution; batch run that committed this range"),
		field.Int("batch_index").
			Positive().
			Comment("1-based commit order within the execution"),
		field.Int64("lower_bound").
			Comment("Exclusive lower cursor bound of the committed range"),
		field.Int64("upper_bound").
			Comment("Inclusive upper cursor bound of the committed range"),
		field.Int64("rows_affected").
			Default(0),
		field.Time("created_at").
			Default(time.Now).
			Immutable(),
	}
}

// Edges points to the execution that owns the range.
func (MigrationBatch) Edges() []ent.Edge {
	return []ent.Edge{
		edge.
			From("execution", MigrationExecution.Type).
			Field("execution_id").
			Ref("batches").
			Unique().
			Required(),
	}
}

// Indexes keeps the reverse walk ordered and idempotent.
func (MigrationBatch) Indexes() []ent.Index {
	return []ent.Index{
		index.Fields("execution_id", "batch_index").Unique(),
	}
}
