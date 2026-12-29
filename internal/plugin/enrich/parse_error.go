package enrich

import (
	"encoding/json"
	"errors"
	"fmt"
)

type ParseErrorCategory string

const (
	ParseErrUnmarshal    ParseErrorCategory = "unmarshal_failure"
	ParseErrTypeMismatch ParseErrorCategory = "type_mismatch"
	ParseErrEmptyResult  ParseErrorCategory = "empty_result"
	ParseErrTruncated    ParseErrorCategory = "truncated_output"
	ParseErrRefusal      ParseErrorCategory = "model_refusal"
)

type ParseError struct {
	Stage    string
	Category ParseErrorCategory
	Field    string
	Bytes    int
}

func (e *ParseError) Error() string {
	if e.Field != "" {
		return fmt.Sprintf("%s: %s at %q (%d bytes of model output)",
			e.Stage, e.Category, e.Field, e.Bytes)
	}
	return fmt.Sprintf("%s: %s (%d bytes of model output)", e.Stage, e.Category, e.Bytes)
}

func newParseError(stage string, respBytes int, err error) *ParseError {
	pe := &ParseError{Stage: stage, Category: ParseErrUnmarshal, Bytes: respBytes}
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &typeErr) {
		pe.Category = ParseErrTypeMismatch
		pe.Field = typeErr.Field
	}
	return pe
}

func emptyResultError(stage string, respBytes int) *ParseError {
	return &ParseError{Stage: stage, Category: ParseErrEmptyResult, Bytes: respBytes}
}

func truncatedOutputError(stage string, respBytes int) *ParseError {
	return &ParseError{Stage: stage, Category: ParseErrTruncated, Bytes: respBytes}
}

func refusalOutputError(stage string, respBytes int) *ParseError {
	return &ParseError{Stage: stage, Category: ParseErrRefusal, Bytes: respBytes}
}
