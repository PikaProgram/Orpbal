package handler

import (
	"encoding/json"
	"regexp"

	"github.com/gin-gonic/gin"
	"github.com/rs/zerolog"

	"Orpbal/internal/tracing"
)

// sensitiveParam marks parameter names whose values must never reach the
// structured log stream.
var sensitiveParam = regexp.MustCompile(`(?i)(password|passwd|secret|token|cookie|authorization|credential|session|dsn)`)

// redactParams renders parameter values as JSON with sensitive names masked.
func redactParams(sources ...*map[string]any) string {
	out := map[string]any{}
	for _, source := range sources {
		if source == nil {
			continue
		}
		for key, value := range *source {
			if sensitiveParam.MatchString(key) {
				out[key] = "[REDACTED]"
				continue
			}
			out[key] = value
		}
	}
	blob, err := json.Marshal(out)
	if err != nil {
		return ""
	}
	const max = 2000
	if len(blob) > max {
		return string(blob[:max]) + "..."
	}
	return string(blob)
}

// activitySQLState pulls a five-character SQLSTATE (e.g. 40P01) out of a
// driver error string for structured activity logs.
var activitySQLState = regexp.MustCompile(`\b([0-9]{2}[0-9A-Z]{3})\b`)

func sqlStateOf(err error) string {
	if err == nil {
		return ""
	}
	return activitySQLState.FindString(err.Error())
}

// activityLogger builds the structured, trace-correlated logger used for
// every target SQL activity (read-only query, mutation, EXPLAIN, schema
// introspection, table counts). It records time/level/event/actor/database/
// status plus optional SQL, duration, rows, error and SQLSTATE.
func (h *Handler) activityLogger(c *gin.Context, event string, connectionID int, statement string) *zerolog.Logger {
	user := h.currentUser(c)
	actorID := 0
	actor := ""
	if user != nil {
		actorID = user.ID
		actor = user.Username
	}
	log := tracing.TraceLogger(h.logger, c.Request.Context()).With().
		Str("event", event).
		Int("database_id", connectionID).
		Int("connection_id", connectionID).
		Str("actor", actor).
		Int("actor_id", actorID)
	if statement != "" {
		log = log.Str("sql", truncateActivitySQL(statement))
	}
	out := log.Logger()
	return &out
}

func truncateActivitySQL(s string) string {
	const max = 2000
	if len(s) > max {
		return s[:max] + "..."
	}
	return s
}

// lifecycleLogger builds the structured, trace-correlated logger used for
// important non-SQL workflow events (submit, approve, reject, rollback,
// forward, compensation, cancel).
func (h *Handler) lifecycleLogger(c *gin.Context, event string) *zerolog.Logger {
	user := h.currentUser(c)
	actorID := 0
	actor := ""
	if user != nil {
		actorID = user.ID
		actor = user.Username
	}
	out := tracing.TraceLogger(h.logger, c.Request.Context()).With().
		Str("event", event).
		Str("actor", actor).
		Int("actor_id", actorID).
		Logger()
	return &out
}
