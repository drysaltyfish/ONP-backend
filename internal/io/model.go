package io

import (
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/jobs"
)

// The formats this slice reads and writes. The import half reads csv and xlsx;
// the export half writes all three.
const (
	FormatCSV  = "csv"
	FormatJSON = "json"
	// FormatXLSX is the spreadsheet format of ticket 16: native number and date
	// cells on the way out, a named worksheet on the way in.
	FormatXLSX = "xlsx"
)

// exportBatch is the page size the pipeline reads at once, and therefore the
// memory bound of an export: one page of records is alive at a time.
const exportBatch = 500

// progressEvery is how many written rows pass between two progress updates. A
// smaller interval turns a large export into a stream of UPDATEs, a larger one
// hides the progress of a medium export.
const progressEvery = 500

// Job parameter keys of an export. The submit handler writes exactly these and
// the worker reads exactly these, so the two halves cannot disagree about what
// was requested.
const (
	paramTableID = "table_id"
	paramFormat  = "format"
	paramViewID  = "view_id"
	paramFilter  = "filter"
	paramFields  = "fields"
)

// ExportInput is the request body of POST /tables/{table_id}/exports.
type ExportInput struct {
	Format string         `json:"format"`
	ViewID string         `json:"view_id"`
	Filter map[string]any `json:"filter"`
	Fields []string       `json:"fields"`
}

// Export is one export task as the status and list endpoints report it. It is a
// projection of the job row, not a second source of truth: status, progress and
// the artifact belong to the task framework.
type Export struct {
	ID          string         `json:"id"`
	Format      string         `json:"format"`
	Status      jobs.Status    `json:"status"`
	Progress    int            `json:"progress"`
	Phase       string         `json:"phase"`
	Rows        int64          `json:"rows"`
	DownloadURL string         `json:"download_url,omitempty"`
	Error       *jobs.JobError `json:"error,omitempty"`
	CreatedAt   time.Time      `json:"created_at"`
	FinishedAt  *time.Time     `json:"finished_at,omitempty"`
	ExpiresAt   time.Time      `json:"expires_at"`
}

// exportPlan is the validated request in the form a job carries it.
type exportPlan struct {
	TableID string
	Format  string
	ViewID  string
	Filter  map[string]any
	Fields  []string
}

// normalize validates and canonicalizes the request shape. It runs at submit
// time, before any job exists, so a client mistake never becomes a task.
func (p *exportPlan) normalize() error {
	switch format := strings.TrimSpace(p.Format); format {
	case FormatCSV, FormatJSON, FormatXLSX:
		p.Format = format
	case "":
		return errField("format", "format is required")
	default:
		return errField("format", "format must be one of csv, json or xlsx")
	}
	p.ViewID = strings.TrimSpace(p.ViewID)
	if p.ViewID == "" {
		p.ViewID = ""
	}
	if len(p.Filter) == 0 {
		p.Filter = nil
	}
	if p.ViewID != "" && p.Filter != nil {
		return errField("view_id", "view_id and filter are mutually exclusive")
	}
	return nil
}

// params renders the request as the job parameters the worker reads back.
func (p exportPlan) params() map[string]any {
	out := map[string]any{paramTableID: p.TableID, paramFormat: p.Format}
	if p.ViewID != "" {
		out[paramViewID] = p.ViewID
	}
	if len(p.Filter) > 0 {
		out[paramFilter] = p.Filter
	}
	if len(p.Fields) > 0 {
		out[paramFields] = p.Fields
	}
	return out
}

// planFromParams decodes the job parameters back into the plan.
func planFromParams(params map[string]any) (exportPlan, error) {
	plan := exportPlan{
		TableID: stringParam(params, paramTableID),
		Format:  stringParam(params, paramFormat),
		ViewID:  stringParam(params, paramViewID),
		Fields:  stringSliceParam(params, paramFields),
	}
	if filter, ok := params[paramFilter].(map[string]any); ok {
		plan.Filter = filter
	}
	if plan.TableID == "" || plan.Format == "" {
		return exportPlan{}, errInternal("the export job carries no table or format")
	}
	return plan, nil
}

// exportOf projects one job row onto the export view.
func exportOf(job jobs.Job) Export {
	return Export{
		ID: job.ID, Format: stringParam(job.Params, paramFormat), Status: job.Status,
		Progress: job.Progress, Phase: job.Phase, Rows: int64Of(job.Result["rows"]),
		DownloadURL: job.DownloadURL, Error: job.Error,
		CreatedAt: job.CreatedAt, FinishedAt: job.FinishedAt, ExpiresAt: job.ExpiresAt,
	}
}

// stringParam reads one string parameter of a job.
func stringParam(params map[string]any, key string) string {
	value, _ := params[key].(string)
	return value
}

// stringSliceParam reads one string list parameter of a job. A jsonb round trip
// turns the list into []any, so both shapes are accepted.
func stringSliceParam(params map[string]any, key string) []string {
	switch typed := params[key].(type) {
	case []string:
		return append([]string(nil), typed...)
	case []any:
		out := make([]string, 0, len(typed))
		for _, item := range typed {
			if text, ok := item.(string); ok {
				out = append(out, text)
			}
		}
		return out
	default:
		return nil
	}
}

// int64Of reads one integer out of a decoded JSON object.
func int64Of(value any) int64 {
	switch typed := value.(type) {
	case int64:
		return typed
	case int:
		return int64(typed)
	case float64:
		return int64(typed)
	case json.Number:
		if parsed, err := typed.Int64(); err == nil {
			return parsed
		}
	}
	return 0
}

// errInternal builds the internal failure whose cause reaches the job error.
func errInternal(message string) *errs.Error {
	return errs.Internal(errors.New(message))
}
