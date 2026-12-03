package handler

import (
	"errors"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"Orpbal/ent/databasegrant"
	"Orpbal/internal/api"
	"Orpbal/internal/target"
)

// ListTableCounts returns exact and estimated row counts for every table.
func (h *Handler) ListTableCounts(c *gin.Context, id api.Id) {
	t, ok := h.authorizedTarget(c, id, "")
	if !ok {
		return
	}
	start := time.Now()
	counts, err := t.TableCounts(c.Request.Context())
	if err != nil {
		h.activityLogger(c, "table_counts", int(id), "").
			Error().Err(err).Str("status", "failed").Str("sqlstate", sqlStateOf(err)).
			Int64("duration_ms", time.Since(start).Milliseconds()).Msg("table count introspection failed")
		writeError(c, http.StatusBadGateway, "target_unreachable", err.Error())
		return
	}
	h.activityLogger(c, "table_counts", int(id), "").
		Info().Str("status", "success").Int("tables", len(counts)).
		Int64("duration_ms", time.Since(start).Milliseconds()).Msg("table counts returned")
	c.JSON(http.StatusOK, counts)
}

// MutateRows applies one insert, update, or delete to a target table.
// Writes are gated to view_edit; the table must have a primary key for
// update and delete so every affected row is unambiguous.
func (h *Handler) MutateRows(c *gin.Context, id api.Id, _ api.MutateRowsParams) {
	body := api.MutateRowsRequest{}
	if !bindJSON(c, &body) {
		return
	}
	t, ok := h.authorizedTarget(c, id, databasegrant.AccessLevelViewEdit)
	if !ok {
		return
	}
	paramColumns := mutationColumns(body)
	params := redactParams(body.Pk, body.Values)
	h.activityLogger(c, "mutation_start", int(id), "").
		Info().Str("status", "running").Str("schema", body.Schema).Str("table", body.Table).
		Str("op", string(body.Op)).Str("param_columns", paramColumns).Str("params", params).
		Msg("row mutation started")
	start := time.Now()
	affected, err := t.Mutate(c.Request.Context(), body)
	if err != nil {
		h.activityLogger(c, "mutation_rollback", int(id), "").
			Error().Err(err).Str("status", "failed").Str("sqlstate", sqlStateOf(err)).
			Str("schema", body.Schema).Str("table", body.Table).Str("op", string(body.Op)).
			Str("param_columns", paramColumns).Str("params", params).
			Int64("duration_ms", time.Since(start).Milliseconds()).Msg("row mutation failed; transaction rolled back")
		if errors.Is(err, target.ErrInvalidMutation) {
			writeError(c, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		writeError(c, http.StatusBadGateway, "target_unreachable", err.Error())
		return
	}
	h.activityLogger(c, "mutation_commit", int(id), "").
		Info().Str("status", "success").Str("schema", body.Schema).Str("table", body.Table).
		Str("op", string(body.Op)).Str("param_columns", paramColumns).Str("params", params).
		Int64("rows", affected).Int64("duration_ms", time.Since(start).Milliseconds()).
		Msg("row mutation committed")
	c.JSON(http.StatusOK, api.MutationResult{Affected: int(affected)})
}

// mutationColumns lists parameter names without logging their values, which
// may be sensitive user data.
func mutationColumns(body api.MutateRowsRequest) string {
	seen := map[string]bool{}
	for _, source := range []*map[string]any{body.Pk, body.Values} {
		if source == nil {
			continue
		}
		for key := range *source {
			seen[key] = true
		}
	}
	keys := make([]string, 0, len(seen))
	for key := range seen {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return strings.Join(keys, ",")
}
