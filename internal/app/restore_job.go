package app

import (
	"context"
	"errors"

	"github.com/bitnp/onp-backend/internal/platform/jobs"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/bitnp/onp-backend/internal/records"
)

// registerRestoreJob installs the worker of the table-level restore (ticket 08)
// on the job framework. The record slice submits the job; the handler lives
// here because a worker runs with the process context, not a request context,
// and rebuilding the caller out of the job is composition work.
func registerRestoreJob(svc *jobs.Service, rec *records.Service) {
	svc.Register(jobs.KindTableRestore, tableRestoreHandler(rec))
}

// tableRestoreHandler adapts records.TableRestore to jobs.Handler. Progress is
// reported by record, and a cancellation request surfaces through
// run.Progress: the next call refuses, the restore returns, and the whole
// transaction rolls back.
func tableRestoreHandler(rec *records.Service) jobs.Handler {
	return func(ctx context.Context, run *jobs.Run) (map[string]any, error) {
		tableID, _ := run.Job.Params["table_id"].(string)
		if tableID == "" {
			return nil, errors.New("table_restore: table_id is required")
		}
		in, err := records.ParseRestoreParams(run.Job.Params)
		if err != nil {
			return nil, err
		}
		// The worker has no request: the tenant and the actor come from the job.
		jobCtx := reqctx.WithTenantID(ctx, run.Job.TenantID)
		jobCtx = reqctx.WithUserID(jobCtx, run.Job.CreatedBy)
		result, err := rec.TableRestore(jobCtx, tableID, in, func(done, total int) error {
			if total <= 0 {
				return nil
			}
			return run.Progress(done*100/total, "restoring")
		})
		if err != nil {
			return nil, err
		}
		return result.JobResult(), nil
	}
}
