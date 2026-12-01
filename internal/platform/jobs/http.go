package jobs

import (
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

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

// contentDisposition builds the attachment header of a download: the ASCII
// fallback older clients read, plus the exact UTF-8 name in filename* (RFC 6266
// §4.3 with the RFC 5987 encoding). fmt's %q is a Go source literal, not a
// header parameter: it left the raw bytes of a CJK name between the quotes,
// which browsers render as mojibake.
func contentDisposition(filename string) string {
	return fmt.Sprintf("attachment; filename=%q; filename*=UTF-8''%s",
		asciiFilenameFallback(filename), encodeRFC5987(filename))
}

// asciiFilenameFallback is the value of the filename= parameter: every
// character that is not printable ASCII becomes an underscore, because that
// parameter is what a client without filename* support will read. The exact
// name is not lost, it travels in filename*.
func asciiFilenameFallback(name string) string {
	var b strings.Builder
	for _, r := range name {
		if r < 0x20 || r > 0x7e || r == '"' || r == '\\' {
			b.WriteByte('_')
			continue
		}
		b.WriteRune(r)
	}
	if b.Len() == 0 {
		return "artifact"
	}
	return b.String()
}

// encodeRFC5987 percent-encodes name as the ext-value of filename*: only the
// RFC 5987 attr-char set passes through, every other byte of the UTF-8 form
// becomes %XX. Spaces, quotes and the header separators ";," are therefore
// escaped, which is what makes the parameter parseable.
func encodeRFC5987(name string) string {
	const attrChars = "!#$&+-.^_|~"
	var b strings.Builder
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			strings.IndexByte(attrChars, c) >= 0:
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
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
	w.Header().Set("Content-Disposition", contentDisposition(artifact.Filename))
	w.Header().Set("Content-Length", strconv.FormatInt(artifact.ByteSize, 10))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	if _, err := io.Copy(w, body); err != nil {
		// The status is already sent: the only honest signal left is the log.
		s.log.WarnContext(r.Context(), "artifact download interrupted",
			"artifact_id", artifact.ID, "error", err)
	}
}
