package jobs_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bitnp/onp-backend/internal/platform/jobs"
)

const exportCSV = "id,name\n1,alpha\n2,beta\n"

// TestArtifactDownloadLifecycle walks the whole artifact contract: the bytes are
// stored under the server's own path, downloadable with a bearer token, gone
// from other tenants and 410 once the seven-day window closed.
func TestArtifactDownloadLifecycle(t *testing.T) {
	h := newHarness(t)
	var artifactID string
	h.svc.Register(jobs.KindExport, func(ctx context.Context, run *jobs.Run) (map[string]any, error) {
		artifact, err := run.Artifact(ctx, jobs.ArtifactInput{
			Kind: jobs.ArtifactExport, Filename: "report.csv", ContentType: "text/csv",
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
	done := h.waitStatus(job.ID, jobs.StatusSucceeded)
	if done.DownloadURL != "/v1/artifacts/"+artifactID+"/content" {
		t.Fatalf("download_url = %q, want the content endpoint", done.DownloadURL)
	}

	record := h.artifact(artifactID)
	if record.ByteSize != int64(len(exportCSV)) {
		t.Fatalf("byte_size = %d, want %d", record.ByteSize, len(exportCSV))
	}
	sum := sha256.Sum256([]byte(exportCSV))
	if record.ChecksumSHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("checksum = %q, want the sha256 of the stored bytes", record.ChecksumSHA256)
	}
	if want := filepath.Join(h.dir, h.tenant.TenantID, job.ID, artifactID); record.StoragePath != want {
		t.Fatalf("storage path = %q, want %q", record.StoragePath, want)
	}
	if record.Filename != "report.csv" || record.ContentType != "text/csv" {
		t.Fatalf("artifact = %+v, want report.csv text/csv", record)
	}
	if got := record.ExpiresAt.Sub(h.clk.Now()); got != jobs.ArtifactRetention {
		t.Fatalf("expires_at - now = %v, want %v", got, jobs.ArtifactRetention)
	}
	if !fileExists(record.StoragePath) {
		t.Fatalf("the artifact bytes are missing at %s", record.StoragePath)
	}

	res := h.do(http.MethodGet, "/v1/artifacts/"+artifactID+"/content")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("download = %d, want 200: %s", res.StatusCode, readAll(t, res))
	}
	body := readAll(t, res)
	if string(body) != exportCSV {
		t.Fatalf("downloaded %q, want %q", body, exportCSV)
	}
	if got := res.Header.Get("Content-Type"); got != "text/csv" {
		t.Fatalf("content type = %q, want text/csv", got)
	}
	if got := res.Header.Get("Content-Disposition"); !strings.Contains(got, `filename="report.csv"`) {
		t.Fatalf("content disposition = %q, want an attachment named report.csv", got)
	}
	// exportCSV is 23 bytes: the header reports the stored size, not a value the
	// handler recomputes.
	if got := res.Header.Get("Content-Length"); got != "23" {
		t.Fatalf("content length = %q, want 23", got)
	}

	// A missing credential is a 401 before the artifact is even looked up.
	res = h.doAs("", "", http.MethodGet, "/v1/artifacts/"+artifactID+"/content")
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated download = %d, want 401", res.StatusCode)
	}

	other := h.stack.Seed().NewTenant()
	res = h.doAs(other.TenantID, other.UserID, http.MethodGet, "/v1/artifacts/"+artifactID+"/content")
	if res.StatusCode != http.StatusNotFound || decodeError(t, res).Error.Code != "artifact.not_found" {
		t.Fatalf("foreign artifact = %d, want 404 artifact.not_found", res.StatusCode)
	}
	res = h.do(http.MethodGet, "/v1/artifacts/01J0000000000000000000000ZZ/content")
	if res.StatusCode != http.StatusNotFound || decodeError(t, res).Error.Code != "artifact.not_found" {
		t.Fatalf("unknown artifact = %d, want 404 artifact.not_found", res.StatusCode)
	}

	// Past the seven-day window the row survives (that is what keeps 410 apart
	// from 404) and the bytes are gone.
	h.clk.Set(h.clk.Now().Add(8 * 24 * time.Hour))
	result, err := h.svc.Expire(context.Background())
	if err != nil {
		t.Fatalf("expire: %v", err)
	}
	if result.ExpiredArtifacts != 1 {
		t.Fatalf("expired artifacts = %d, want 1", result.ExpiredArtifacts)
	}
	if fileExists(record.StoragePath) {
		t.Fatalf("the bytes of an expired artifact are still on disk: %s", record.StoragePath)
	}
	res = h.do(http.MethodGet, "/v1/artifacts/"+artifactID+"/content")
	if res.StatusCode != http.StatusGone || decodeError(t, res).Error.Code != "artifact.expired" {
		t.Fatalf("expired artifact = %d, want 410 artifact.expired", res.StatusCode)
	}
	expired, err := h.svc.Get(h.ctx(), job.ID)
	if err != nil {
		t.Fatalf("get job: %v", err)
	}
	if expired.DownloadURL != "" {
		t.Fatalf("download_url = %q, want empty once the artifact expired", expired.DownloadURL)
	}
	if actions := h.auditActions(artifactID); len(actions) != 1 || actions[0] != "artifact.expire" {
		t.Fatalf("audit actions = %v, want [artifact.expire]", actions)
	}
}

// TestArtifactFilenameCannotEscapeTheStore: a caller-supplied name is reduced to
// a display name, and the on-disk path is built from server-minted ids only.
func TestArtifactFilenameCannotEscapeTheStore(t *testing.T) {
	cases := []struct {
		given string
		want  string
	}{
		{"../../etc/passwd", "passwd"},
		{"/etc/shadow", "shadow"},
		{"C:\\Windows\\cmd.exe", "cmd.exe"},
		{"..", "artifact"},
		{"report.csv", "report.csv"},
		{"bad\x00name\n.csv", "badname.csv"},
	}
	h := newHarness(t)
	ids := make([]string, 0, len(cases))
	h.svc.Register(jobs.KindExport, func(ctx context.Context, run *jobs.Run) (map[string]any, error) {
		for _, c := range cases {
			artifact, err := run.Artifact(ctx, jobs.ArtifactInput{
				Kind: jobs.ArtifactExport, Filename: c.given, ContentType: "text/csv",
				Body: strings.NewReader("x"),
			})
			if err != nil {
				return nil, err
			}
			ids = append(ids, artifact.ID)
		}
		return nil, nil
	})
	h.start()
	job := h.submit(jobs.SubmitInput{Type: jobs.KindExport})
	h.waitStatus(job.ID, jobs.StatusSucceeded)

	if len(ids) != len(cases) {
		t.Fatalf("stored %d artifacts, want %d", len(ids), len(cases))
	}
	for i, c := range cases {
		record := h.artifact(ids[i])
		if record.Filename != c.want {
			t.Errorf("filename %q sanitized to %q, want %q", c.given, record.Filename, c.want)
		}
		want := filepath.Join(h.dir, h.tenant.TenantID, job.ID, ids[i])
		if record.StoragePath != want {
			t.Errorf("storage path for %q = %q, want %q", c.given, record.StoragePath, want)
		}
		if strings.Contains(record.StoragePath, "etc") || strings.Contains(record.StoragePath, "passwd") {
			t.Errorf("storage path %q contains caller input", record.StoragePath)
		}
	}
}

// TestExpirePurgesOldJobs removes the job record (and the artifact row with it)
// once the thirty-day retention passed.
func TestExpirePurgesOldJobs(t *testing.T) {
	h := newHarness(t)
	var artifactID string
	h.svc.Register(jobs.KindExport, func(ctx context.Context, run *jobs.Run) (map[string]any, error) {
		artifact, err := run.Artifact(ctx, jobs.ArtifactInput{
			Kind: jobs.ArtifactExport, Filename: "report.csv", ContentType: "text/csv",
			Body: strings.NewReader(exportCSV),
		})
		if err != nil {
			return nil, err
		}
		artifactID = artifact.ID
		return nil, nil
	})
	h.start()
	job := h.submit(jobs.SubmitInput{Type: jobs.KindExport})
	h.waitStatus(job.ID, jobs.StatusSucceeded)
	path := h.artifact(artifactID).StoragePath

	h.clk.Set(h.clk.Now().Add(31 * 24 * time.Hour))
	result, err := h.svc.Expire(context.Background())
	if err != nil {
		t.Fatalf("expire: %v", err)
	}
	if result.DeletedJobs != 1 {
		t.Fatalf("deleted jobs = %d, want 1", result.DeletedJobs)
	}
	if fileExists(path) {
		t.Fatalf("the artifact file of a purged job survived: %s", path)
	}
	res := h.do(http.MethodGet, "/v1/jobs/"+job.ID)
	if res.StatusCode != http.StatusNotFound || decodeError(t, res).Error.Code != "job.not_found" {
		t.Fatalf("purged job = %d, want 404 job.not_found", res.StatusCode)
	}
}
