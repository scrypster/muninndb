package rest

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/scrypster/muninndb/internal/engine"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/storage/erf"
	"github.com/scrypster/muninndb/internal/transport/mbp"
)

func decodeRequest[T any](body io.Reader) (*T, error) {
	decoder := json.NewDecoder(body)
	decoder.DisallowUnknownFields()
	var req *T
	if err := decoder.Decode(&req); err != nil {
		return nil, fmt.Errorf("invalid request body: %w", err)
	}
	if _, err := decoder.Token(); req == nil || err != io.EOF {
		return nil, errors.New("request body must contain one JSON object")
	}
	return req, nil
}

func (s *Server) sendEngramWriteError(r *http.Request, w http.ResponseWriter, err error) {
	if size, ok := errors.AsType[*erf.FieldSizeError](err); ok {
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, size.Error())
		return
	}
	switch {
	case errors.Is(err, engine.ErrInvalidID):
		s.sendError(r, w, http.StatusBadRequest, ErrInvalidEngram, err.Error())
	case errors.Is(err, engine.ErrInvalidRequest):
		s.sendError(r, w, http.StatusUnprocessableEntity, ErrInvalidEngram, err.Error())
	case errors.Is(err, engine.ErrAppendForbidden):
		s.sendError(r, w, http.StatusForbidden, ErrVaultForbidden, err.Error())
	case errors.Is(err, engine.ErrEvolveTargetSuperseded), errors.Is(err, engine.ErrEngramSoftDeleted), errors.Is(err, engine.ErrEngramArchived):
		s.sendError(r, w, http.StatusConflict, ErrInvalidAssociation, err.Error())
	default:
		s.sendError(r, w, http.StatusInternalServerError, ErrStorageError, err.Error())
	}
}

type activateBody struct {
	ActivateRequest
	Since  *time.Time `json:"since"`
	Before *time.Time `json:"before"`
}

func decodeActivation(body io.Reader) (*ActivateRequest, error) {
	req, err := decodeRequest[activateBody](body)
	if err != nil {
		return nil, err
	}
	for i := range req.Filters {
		if err := parseFilter(&req.Filters[i]); err != nil {
			return nil, fmt.Errorf("filters[%d]: %w", i, err)
		}
	}
	if req.Since != nil {
		req.Filters = append(req.Filters, mbp.Filter{Field: "created_after", Op: ">=", Value: *req.Since})
	}
	if req.Before != nil {
		req.Filters = append(req.Filters, mbp.Filter{Field: "created_before", Op: "<", Value: *req.Before})
	}
	return &req.ActivateRequest, nil
}

func parseFilter(f *mbp.Filter) error {
	switch f.Field {
	case "created_after", "created_before":
		if f.Field == "created_after" && !slices.Contains([]string{"", "gt", "gte", ">", ">="}, f.Op) {
			return errors.New("created_after requires > or >=")
		}
		if f.Field == "created_before" && !slices.Contains([]string{"", "lt", "lte", "<", "<="}, f.Op) {
			return errors.New("created_before requires < or <=")
		}
		value, _ := f.Value.(string)
		stamp, err := time.Parse(time.RFC3339, value)
		if err != nil {
			stamp, err = time.Parse(time.DateOnly, value)
		}
		if err != nil {
			return fmt.Errorf("%s requires an RFC 3339 timestamp or YYYY-MM-DD", f.Field)
		}
		f.Value = stamp
	case "state":
		name, _ := f.Value.(string)
		state, err := storage.ParseLifecycleState(name)
		if err != nil {
			return err
		}
		if f.Op != "eq" && f.Op != "neq" {
			return errors.New("state requires op eq or neq")
		}
		f.Value = state
	case "tags_all", "tags_any", "tag_prefix":
		if f.Field == "tag_prefix" && !slices.Contains([]string{"", "eq", "gt", "gte", "lt", "lte"}, f.Op) {
			return errors.New("tag_prefix requires eq, gt, gte, lt or lte")
		}
		if op, ok := strings.CutPrefix(f.Field, "tags_"); ok && f.Op != "" && f.Op != op {
			return fmt.Errorf("invalid operator for %s", f.Field)
		}
		values, _ := f.Value.([]any)
		if len(values) == 0 || (f.Field == "tag_prefix" && len(values) != 2) {
			return fmt.Errorf("invalid %s array length", f.Field)
		}
		tags := make([]string, len(values))
		for i, raw := range values {
			tag, ok := raw.(string)
			if !ok {
				return fmt.Errorf("%s requires an array of strings", f.Field)
			}
			tags[i] = tag
		}
		f.Value = tags
	default:
		return fmt.Errorf("unknown filter field %q", f.Field)
	}
	return nil
}
