package views

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/bitnp/onp-backend/internal/platform/errs"
	"github.com/bitnp/onp-backend/internal/platform/httpx"
	"github.com/bitnp/onp-backend/internal/platform/pagination"
	"github.com/bitnp/onp-backend/internal/platform/reqctx"
	"github.com/bitnp/onp-backend/internal/records"
	"github.com/go-chi/chi/v5"
)

// Mount registers the view endpoints under /v1. Every route is a flattened
// path so the root composition can mount several slices on the same prefixes.
// The form and sharing endpoints of the OpenAPI document are deliberately not
// mounted: M1 answers 404 for them.
func (s *Service) Mount(r chi.Router) {
	r.Get("/tables/{table_id}/views", s.handleList)
	r.Post("/tables/{table_id}/views", s.handleCreate)
	r.Get("/views/{view_id}", s.handleGet)
	r.Patch("/views/{view_id}", s.handleUpdate)
	r.Delete("/views/{view_id}", s.handleDelete)
	r.Post("/views/{view_id}/duplicate", s.handleDuplicate)
	r.Get("/views/{view_id}/records", s.handleRecords)
}

type viewListResponse struct {
	Items []View `json:"items"`
}

// pageResponse is the view records envelope. total is present in offset mode
// only, next_cursor while another page exists, warnings when a stored
// configuration member was ignored.
type pageResponse struct {
	Items      []records.Record `json:"items"`
	Total      *int             `json:"total,omitempty"`
	NextCursor string           `json:"next_cursor,omitempty"`
	Warnings   []Warning        `json:"warnings,omitempty"`
}

func (s *Service) fail(w http.ResponseWriter, r *http.Request, err error) {
	errs.LogWrite(r.Context(), s.log, w, r, err)
}

func viewIDOf(r *http.Request) string { return chi.URLParam(r, "view_id") }

func (s *Service) handleList(w http.ResponseWriter, r *http.Request) {
	views, err := s.List(r.Context(), chi.URLParam(r, "table_id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, viewListResponse{Items: views})
}

func (s *Service) handleCreate(w http.ResponseWriter, r *http.Request) {
	var in Input
	if err := decodeBody(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	view, err := s.Create(r.Context(), chi.URLParam(r, "table_id"), in)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, view)
}

func (s *Service) handleGet(w http.ResponseWriter, r *http.Request) {
	view, err := s.Get(r.Context(), viewIDOf(r))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, view)
}

func (s *Service) handleUpdate(w http.ResponseWriter, r *http.Request) {
	var patch Patch
	if err := decodeBody(r, &patch); err != nil {
		s.fail(w, r, err)
		return
	}
	view, err := s.Update(r.Context(), viewIDOf(r), patch)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, view)
}

func (s *Service) handleDelete(w http.ResponseWriter, r *http.Request) {
	if err := s.Delete(r.Context(), viewIDOf(r)); err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.NoContent(w)
}

func (s *Service) handleDuplicate(w http.ResponseWriter, r *http.Request) {
	view, err := s.Duplicate(r.Context(), viewIDOf(r))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, view)
}

func (s *Service) handleRecords(w http.ResponseWriter, r *http.Request) {
	tenantID := reqctx.TenantID(r.Context())
	params, err := pagination.Parse(r, s.limitProvider(), tenantID)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	page, err := s.Records(r.Context(), viewIDOf(r), PageParams{
		Limit: params.Limit, Offset: params.Offset, Cursor: params.Cursor,
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusOK, pageResponse{
		Items: page.Items, Total: page.Total, NextCursor: page.NextCursor, Warnings: page.Warnings,
	})
}

// decodeBody decodes a request body keeping numbers as json.Number: a decimal
// filter value stored in a view configuration must not be rounded through
// float64.
func decodeBody(r *http.Request, dst any) error {
	decoder := json.NewDecoder(r.Body)
	decoder.UseNumber()
	if err := decoder.Decode(dst); err != nil {
		if errors.Is(err, io.EOF) {
			return errs.Invalid("request body is required")
		}
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return errs.New("request.too_large", http.StatusRequestEntityTooLarge, "request body too large")
		}
		return errs.Invalid("invalid JSON body")
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return errs.Invalid("request body must contain a single JSON value")
	}
	return nil
}

// limitProvider adapts the configured page cap to the pagination parser.
func (s *Service) limitProvider() pagination.LimitProvider {
	if s.config == nil {
		return nil
	}
	return s.config.Limits()
}
