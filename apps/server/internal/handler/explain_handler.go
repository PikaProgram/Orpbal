package handler

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"Orpbal/internal/api"
	"Orpbal/internal/target"
)

// ExplainDatabaseQuery returns the execution plan for a statement. MySQL
// returns tabular rows instead of plan nodes.
func (h *Handler) ExplainDatabaseQuery(c *gin.Context, id api.Id, _ api.ExplainDatabaseQueryParams) {
	body := api.ExplainQueryRequest{}
	if !bindJSON(c, &body) {
		return
	}
	if err := target.ReadableStatement(body.Sql); err != nil {
		writeFields(c, map[string]string{"sql": err.Error()})
		return
	}
	t, ok := h.authorizedTarget(c, id, "")
	if !ok {
		return
	}
	analyze := false
	if body.Analyze != nil {
		analyze = *body.Analyze
	}
	h.activityLogger(c, "explain_start", int(id), body.Sql).
		Info().Str("status", "running").Bool("analyze", analyze).Msg("explain started")
	start := time.Now()
	result, err := t.Explain(c.Request.Context(), body.Sql, analyze)
	if err != nil {
		h.activityLogger(c, "explain_rollback", int(id), body.Sql).
			Error().Err(err).Str("status", "failed").Str("sqlstate", sqlStateOf(err)).
			Int64("duration_ms", time.Since(start).Milliseconds()).Msg("explain failed")
		writeError(c, http.StatusBadGateway, "target_unreachable", err.Error())
		return
	}
	rows := 0
	if result.Rows != nil {
		rows = len(result.Rows)
	}
	h.activityLogger(c, "explain_result", int(id), body.Sql).
		Info().Str("status", "success").Bool("analyze", analyze).
		Int("rows", rows).Int("nodes", len(result.Nodes)).
		Int64("duration_ms", time.Since(start).Milliseconds()).Msg("explain returned")
	c.JSON(http.StatusOK, toAPIExplainResult(result))
}

func toAPIExplainResult(result target.ExplainResult) api.ExplainResult {
	nodes := make([]api.ExplainNode, 0, len(result.Nodes))
	for _, node := range result.Nodes {
		nodes = append(nodes, toAPIExplainNode(node))
	}
	out := api.ExplainResult{
		Engine:  api.Engine(result.Engine),
		Analyze: result.Analyze,
		Nodes:   nodes,
	}
	if result.Columns != nil {
		columns := result.Columns
		out.Columns = &columns
	}
	if result.Rows != nil {
		rows := make([]*[]any, 0, len(result.Rows))
		for _, row := range result.Rows {
			values := row
			rows = append(rows, &values)
		}
		out.Rows = &rows
	}
	return out
}

func toAPIExplainNode(node target.ExplainNode) api.ExplainNode {
	out := api.ExplainNode{
		NodeType:          node.NodeType,
		StartupCost:       node.StartupCost,
		TotalCost:         node.TotalCost,
		PlanRows:          node.PlanRows,
		PlanWidth:         node.PlanWidth,
		ActualStartupTime: node.ActualStartupTime,
		ActualTotalTime:   node.ActualTotalTime,
		ActualRows:        node.ActualRows,
		ActualLoops:       node.ActualLoops,
	}
	if node.Relation != "" {
		out.Relation = &node.Relation
	}
	if node.Alias != "" {
		out.Alias = &node.Alias
	}
	if node.Index != "" {
		out.Index = &node.Index
	}
	if node.JoinType != "" {
		out.JoinType = &node.JoinType
	}
	if node.ScanDirection != "" {
		out.ScanDirection = &node.ScanDirection
	}
	if node.Filter != "" {
		out.Filter = &node.Filter
	}
	if node.IndexCond != "" {
		out.IndexCond = &node.IndexCond
	}
	if node.SortKey != nil {
		out.SortKey = &node.SortKey
	}
	if len(node.Children) > 0 {
		children := make([]api.ExplainNode, 0, len(node.Children))
		for _, child := range node.Children {
			children = append(children, toAPIExplainNode(child))
		}
		out.Children = &children
	}
	return out
}
