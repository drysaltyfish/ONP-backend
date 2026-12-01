package jobs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/bitnp/onp-backend/internal/platform/errs"
)

const (
	// DefaultArtifactDir is the artifact root when neither the composition nor
	// the environment names one.
	DefaultArtifactDir = "./data/artifacts"
	// maxFilenameLength bounds the stored display name of an artifact.
	maxFilenameLength = 120
	// defaultContentType is what an artifact declares when the caller has no
	// better guess.
	defaultContentType = "application/octet-stream"
)

// ArtifactInput is what a handler supplies to store one output.
type ArtifactInput struct {
	Kind        ArtifactKind
	Filename    string
	ContentType string
	// Body is streamed to disk; it is never buffered in memory.
	Body io.Reader
}

// ArtifactDir resolves the artifact root: the explicit directory, else
// ARTIFACT_DIR, else DefaultArtifactDir. It is the single place the rule
// lives, so the composition and the tests cannot disagree.
func ArtifactDir(dir string) string {
	if dir != "" {
		return dir
	}
	if fromEnv := strings.TrimSpace(os.Getenv("ARTIFACT_DIR")); fromEnv != "" {
		return fromEnv
	}
	return DefaultArtifactDir
}

// sanitizeFilename turns a caller-supplied name into a display name that is
// safe to store and to put in a Content-Disposition header. The result never
// contains a path separator, a traversal segment or a control character, and
// it is never used to build a disk path: the on-disk name is the artifact id.
func sanitizeFilename(name string) string {
	base := name
	if i := strings.LastIndexAny(base, "\\/"); i >= 0 {
		base = base[i+1:]
	}
	base = strings.TrimLeft(base, ".")
	var b strings.Builder
	for _, r := range base {
		switch {
		case r == '\uFFFD':
			continue
		case unicode.IsControl(r):
			continue
		case strings.ContainsRune(`/\\:*?"<>|`, r):
			b.WriteRune('_')
		default:
			b.WriteRune(r)
		}
	}
	out := strings.TrimSpace(b.String())
	out = strings.TrimLeft(out, " .")
	if len(out) > maxFilenameLength {
		out = out[:maxFilenameLength]
	}
	if out == "" {
		out = "artifact"
	}
	return out
}

// SafeSegment reports whether an identifier can be a path segment. The ids are
// minted by the service itself, so a rejection is a programming error; the
// check exists so no code path can ever concatenate caller input into a path.
//
// It is exported because the staging root of the imports slice lives beside the
// artifact root: both slices need the same segment rule, and a second copy is
// how the two roots would drift apart (ticket 26, item 2).
func SafeSegment(value string) bool {
	if value == "" || value == "." || value == ".." {
		return false
	}
	return !strings.ContainsAny(value, "\\/\x00")
}

// artifactPath is the on-disk location of one artifact:
// <root>/<tenant>/<job>/<artifact>. Every segment is a server-minted id, so the
// path never contains anything a caller supplied.
func (s *Service) artifactPath(tenantID, jobID, artifactID string) (string, error) {
	for _, segment := range []string{tenantID, jobID, artifactID} {
		if !SafeSegment(segment) {
			return "", fmt.Errorf("jobs: unsafe artifact path segment %q", segment)
		}
	}
	return filepath.Join(s.dir, tenantID, jobID, artifactID), nil
}

// storeArtifact streams one output to disk and records its metadata. The file
// is written to a temporary name first and only renamed once it is complete,
// so a concurrent download never sees a partial artifact.
func (s *Service) storeArtifact(ctx context.Context, job Job, in ArtifactInput) (Artifact, error) {
	if !in.Kind.Valid() {
		return Artifact{}, errs.Invalid("unknown artifact kind")
	}
	if in.Body == nil {
		return Artifact{}, errors.New("jobs: artifact body is required")
	}
	artifact := Artifact{
		ID:          s.ids.New(),
		TenantID:    job.TenantID,
		JobID:       job.ID,
		Kind:        in.Kind,
		Filename:    sanitizeFilename(in.Filename),
		ContentType: in.ContentType,
		CreatedAt:   s.clock.Now().UTC(),
	}
	if artifact.ContentType == "" {
		artifact.ContentType = defaultContentType
	}
	artifact.ExpiresAt = artifact.CreatedAt.Add(ArtifactRetention)
	path, err := s.artifactPath(job.TenantID, job.ID, artifact.ID)
	if err != nil {
		return Artifact{}, err
	}
	written, checksum, err := writeArtifactFile(path, in.Body)
	if err != nil {
		return Artifact{}, err
	}
	artifact.ByteSize = written
	artifact.ChecksumSHA256 = checksum
	artifact.storagePath = path
	if err := insertArtifact(ctx, s.pool, artifact); err != nil {
		_ = os.Remove(path)
		return Artifact{}, err
	}
	return artifact, nil
}

// writeArtifactFile streams src into a temporary file next to path, hashing
// while it copies, and renames it into place only when the copy succeeded.
func writeArtifactFile(path string, src io.Reader) (int64, string, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return 0, "", fileError(err)
	}
	tmp := path + ".part"
	file, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o640)
	if err != nil {
		return 0, "", fileError(err)
	}
	digest := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(file, digest), src)
	closeErr := file.Close()
	if copyErr != nil {
		_ = os.Remove(tmp)
		return 0, "", fileError(copyErr)
	}
	if closeErr != nil {
		_ = os.Remove(tmp)
		return 0, "", fileError(closeErr)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return 0, "", fileError(err)
	}
	return written, hex.EncodeToString(digest.Sum(nil)), nil
}

// OpenArtifact resolves one artifact for the caller's tenant and returns its
// metadata plus a reader over the stored bytes. An expired artifact is a 410,
// an unknown or foreign one a 404: the row survives expiry precisely so the
// two answers stay distinguishable.
func (s *Service) OpenArtifact(ctx context.Context, id string) (Artifact, io.ReadCloser, error) {
	artifact, err := getArtifact(ctx, s.pool, tenantOf(ctx), id)
	if err != nil {
		return Artifact{}, nil, err
	}
	job, err := getJobByID(ctx, s.pool, artifact.JobID)
	if err != nil {
		return Artifact{}, nil, err
	}
	if job.TenantID != artifact.TenantID {
		return Artifact{}, nil, errArtifactNotFound()
	}
	if artifact.Expired(s.clock.Now().UTC()) {
		return Artifact{}, nil, errArtifactExpired()
	}
	file, err := os.Open(artifact.storagePath)
	if err != nil {
		if os.IsNotExist(err) {
			return Artifact{}, nil, errArtifactExpired()
		}
		return Artifact{}, nil, fileError(err)
	}
	return s.decorateArtifact(artifact), file, nil
}

// deleteArtifact removes the bytes and the row of one artifact of the given
// tenant. It is used when a failed or cancelled attempt must not leave a
// downloadable output behind. The tenant is a parameter, never read from ctx: a
// worker carries no request identity, and asking for tenant "" used to turn the
// delete into a silent 404 (the P1 this signature ends).
func (s *Service) deleteArtifact(ctx context.Context, tenantID, id string) error {
	artifact, err := getArtifact(ctx, s.pool, tenantID, id)
	if err != nil {
		if apiErr, ok := errs.As(err); ok && apiErr.Code == "artifact.not_found" {
			return nil
		}
		return err
	}
	if _, err := s.pool.Exec(ctx, `DELETE FROM job_artifacts WHERE id=$1`, id); err != nil {
		return err
	}
	if err := os.Remove(artifact.storagePath); err != nil && !os.IsNotExist(err) {
		return fileError(err)
	}
	return nil
}

// fileError classifies a filesystem failure. Artifact IO is one of the
// non-database sources the persistence convention still allows through
// errs.Internal, and it is classified here once instead of at every call site.
func fileError(err error) error {
	return errs.Internal(err)
}

// removeFile removes one stored artifact file, ignoring a missing file.
func removeFile(path string) error {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return fileError(err)
	}
	return nil
}
