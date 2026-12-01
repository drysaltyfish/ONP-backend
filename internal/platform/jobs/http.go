package jobs

import (
	"fmt"
	"io"
	"net/http"
	"strconv"

	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/httpx"
)

// Routes describes the job and artifact endpoints. The content endpoint is a
// bare handler on purpose: it streams the stored bytes instead of encoding a
// JSON result, so it is registered in docs/agents/http-layer.md §2.
func (s *Service) Routes() []httpx.Route {
	return []httpx.Route{
		httpx.Get("/jobs/{job_id}", httpx.Endpoint(s.handleGet)),
		httpx.Post("/jobs/{job_id}/cancel", httpx.Endpoint(s.handleCancel)),
		httpx.Post("/jobs/{job_id}/retry", httpx.Endpoint(s.handleRetry)),
		httpx.Get("/artifacts/{artifact_id}/content", s.handleArtifactContent).Stream(),
	}
}

func (s *Service) handleGet(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	job, err := s.Get(r.Context(), httpx.PathParam(r, "job_id"))
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: job}, nil
}

func (s *Service) handleCancel(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	job, err := s.Cancel(r.Context(), httpx.PathParam(r, "job_id"))
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: job}, nil
}

func (s *Service) handleRetry(w http.ResponseWriter, r *http.Request) (httpx.Result, error) {
	job, err := s.Retry(r.Context(), httpx.PathParam(r, "job_id"))
	if err != nil {
		return httpx.Result{}, err
	}
	return httpx.Result{Status: http.StatusOK, Body: job}, nil
}

// handleArtifactContent streams one stored artifact. Authentication and the
// tenant check happen before the first byte is written, so a foreign artifact
// is a 404 and an expired one a 410, never a partial download.
func (s *Service) handleArtifactContent(w http.ResponseWriter, r *http.Request) {
	artifact, body, err := s.OpenArtifact(r.Context(), httpx.PathParam(r, "artifact_id"))
	if err != nil {
		errs.LogWrite(r.Context(), s.log, w, r, err)
		return
	}
	defer body.Close()
	w.Header().Set("Content-Type", artifact.ContentType)
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", artifact.Filename))
	w.Header().Set("Content-Length", strconv.FormatInt(artifact.ByteSize, 10))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	if _, err := io.Copy(w, body); err != nil {
		// The status is already sent: the only honest signal left is the log.
		s.log.WarnContext(r.Context(), "artifact download interrupted",
			"artifact_id", artifact.ID, "error", err)
	}
}
