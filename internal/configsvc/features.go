package configsvc

import (
	"net/http"

	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
)

// RequireFeature rejects requests when the named switch is disabled for the
// caller tenant. M1 ships the mechanism only: no production route is wrapped,
// business endpoints attach it when they appear in later milestones.
func (s *Service) RequireFeature(feature string) func(http.Handler) http.Handler {
	known := s.featureKnown(feature)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if known && s.Enabled(reqctx.TenantID(r.Context()), feature) {
				next.ServeHTTP(w, r)
				return
			}
			if !known && s.log != nil {
				s.log.WarnContext(r.Context(), "feature switch is not registered", "feature", feature)
			}
			errs.Write(w, r, featureDisabled(feature))
		})
	}
}

func featureDisabled(feature string) *errs.Error {
	e := errs.New("feature.disabled", http.StatusNotImplemented, "feature is disabled")
	e.Details = map[string]any{"feature": feature}
	return e
}
