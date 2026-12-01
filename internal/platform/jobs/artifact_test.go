package jobs_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"os"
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

// TestCancelRemovesTheArtifactsOfTheAttempt states the F-PLT-005 rule of a
// cancelled execution: the attempt may already have written an output, and that
// output must not survive the cancellation. The row and the bytes are both gone,
// the job advertises no download, and the cancellation is audited.
func TestCancelRemovesTheArtifactsOfTheAttempt(t *testing.T) {
	h := newHarness(t)
	produced := make(chan jobs.Artifact, 1)
	h.svc.Register(jobs.KindExport, func(ctx context.Context, run *jobs.Run) (map[string]any, error) {
		artifact, err := run.Artifact(ctx, jobs.ArtifactInput{
			Kind: jobs.ArtifactExport, Filename: "partial.csv", ContentType: "text/csv",
			Body: strings.NewReader(exportCSV),
		})
		if err != nil {
			return nil, err
		}
		produced <- artifact
		<-ctx.Done()
		return nil, ctx.Err()
	})
	h.start()
	job := h.submit(jobs.SubmitInput{Type: jobs.KindExport})
	h.waitStatus(job.ID, jobs.StatusRunning)
	artifact := <-produced
	path := h.artifact(artifact.ID).StoragePath
	if !fileExists(path) {
		t.Fatalf("the attempt wrote no artifact bytes at %s", path)
	}

	res := h.do(http.MethodPost, "/v1/jobs/"+job.ID+"/cancel")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("cancel = %d, want 200: %s", res.StatusCode, readAll(t, res))
	}
	cancelled := h.waitStatus(job.ID, jobs.StatusCancelled)
	if cancelled.DownloadURL != "" {
		t.Fatalf("a cancelled attempt advertises %q", cancelled.DownloadURL)
	}

	if got := h.artifactRows(artifact.ID); got != 0 {
		t.Fatalf("the artifact row of a cancelled attempt survived (storage %s)", path)
	}
	if fileExists(path) {
		t.Fatalf("the artifact bytes of a cancelled attempt survived at %s", path)
	}
	res = h.do(http.MethodGet, "/v1/artifacts/"+artifact.ID+"/content")
	if res.StatusCode != http.StatusNotFound || decodeError(t, res).Error.Code != "artifact.not_found" {
		t.Fatalf("download of a cancelled artifact = %d, want 404 artifact.not_found", res.StatusCode)
	}
	if actions := h.auditActions(job.ID); len(actions) != 2 || actions[1] != "job.cancel" {
		t.Fatalf("audit actions = %v, want job.submit then job.cancel", actions)
	}
}

// TestExpireRetriesTheArtifactFileRemoval: closing the download window and
// deleting the bytes are one step, so a removal that fails leaves the window
// open for the next sweep to retry. A failed removal must not be reported as an
// expired artifact, which is what used to leave a silent orphan file behind.
func TestExpireRetriesTheArtifactFileRemoval(t *testing.T) {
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

	// Replace the stored file with a non-empty directory: os.Remove refuses it on
	// every supported platform, which is the "file is busy" case of a real host.
	if err := os.Remove(path); err != nil {
		t.Fatalf("clear the artifact file: %v", err)
	}
	if err := os.Mkdir(path, 0o750); err != nil {
		t.Fatalf("occupy the artifact path: %v", err)
	}
	if err := os.WriteFile(filepath.Join(path, "busy"), []byte("x"), 0o640); err != nil {
		t.Fatalf("make the artifact path non-empty: %v", err)
	}

	h.clk.Set(h.clk.Now().Add(8 * 24 * time.Hour))
	result, err := h.svc.Expire(context.Background())
	if err != nil {
		t.Fatalf("expire: %v", err)
	}
	if result.ExpiredArtifacts != 0 {
		t.Fatalf("expired artifacts = %d, want 0 while the bytes could not be removed", result.ExpiredArtifacts)
	}
	if record := h.artifact(artifactID); record.Deleted {
		t.Fatal("the artifact was stamped expired although its bytes could not be removed")
	}

	// The obstruction is gone: the next sweep finishes the job it could not.
	if err := os.RemoveAll(path); err != nil {
		t.Fatalf("clear the artifact path: %v", err)
	}
	result, err = h.svc.Expire(context.Background())
	if err != nil {
		t.Fatalf("retry expire: %v", err)
	}
	if result.ExpiredArtifacts != 1 {
		t.Fatalf("retried sweep expired %d artifacts, want 1", result.ExpiredArtifacts)
	}
	if record := h.artifact(artifactID); !record.Deleted {
		t.Fatal("the retried sweep did not close the download window")
	}
	res := h.do(http.MethodGet, "/v1/artifacts/"+artifactID+"/content")
	if res.StatusCode != http.StatusGone || decodeError(t, res).Error.Code != "artifact.expired" {
		t.Fatalf("expired artifact = %d, want 410 artifact.expired", res.StatusCode)
	}
}
