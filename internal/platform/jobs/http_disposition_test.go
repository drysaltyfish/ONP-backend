package jobs_test

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/bitnp/onp-backend/internal/platform/jobs"
)

// TestArtifactDownloadNamesTheUTF8File pins the Content-Disposition of a
// download to RFC 6266: an ASCII fallback in filename= plus the exact name in
// filename*= (percent-encoded UTF-8). Go's %q is a source-code literal, not a
// header parameter, so a CJK name reached the browser as mojibake.
func TestArtifactDownloadNamesTheUTF8File(t *testing.T) {
	h := newHarness(t)
	const filename = "报表 2026-12.csv"
	var artifactID string
	h.svc.Register(jobs.KindExport, func(ctx context.Context, run *jobs.Run) (map[string]any, error) {
		artifact, err := run.Artifact(ctx, jobs.ArtifactInput{
			Kind: jobs.ArtifactExport, Filename: filename, ContentType: "text/csv",
			Body: strings.NewReader(exportCSV),
		})
		if err != nil {
			return nil, err
		}
		artifactID = artifact.ID
		return map[string]any{"artifact_id": artifact.ID}, nil
	})
	h.start()
	job := h.submit(jobs.SubmitInput{Type: jobs.KindExport})
	h.waitStatus(job.ID, jobs.StatusSucceeded)

	res := h.do(http.MethodGet, "/v1/artifacts/"+artifactID+"/content")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("download = %d, want 200: %s", res.StatusCode, readAll(t, res))
	}
	readAll(t, res)
	header := res.Header.Get("Content-Disposition")

	const extended = "; filename*=UTF-8''"
	i := strings.Index(header, extended)
	if i < 0 {
		t.Fatalf("content disposition = %q, want a filename* parameter carrying %q", header, filename)
	}
	fallback := strings.TrimPrefix(header[:i], "attachment; filename=")
	if fallback == header[:i] {
		t.Fatalf("content disposition = %q, want the ASCII fallback first", header)
	}
	if !strings.HasPrefix(fallback, "\"") || !strings.HasSuffix(fallback, "\"") {
		t.Fatalf("fallback = %q, want one quoted header parameter", fallback)
	}
	for i := 0; i < len(fallback); i++ {
		if fallback[i] >= 0x80 {
			t.Fatalf("fallback = %q, want ASCII only", fallback)
		}
	}
	encoded := header[i+len(extended):]
	if strings.ContainsAny(encoded, "\" ;,") {
		t.Fatalf("filename* = %q, want no header-separating characters", encoded)
	}
	decoded, err := url.PathUnescape(encoded)
	if err != nil {
		t.Fatalf("filename* = %q is not percent-encoded: %v", encoded, err)
	}
	if decoded != filename {
		t.Fatalf("filename* decoded to %q, want %q", decoded, filename)
	}
}
