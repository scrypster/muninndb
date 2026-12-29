package app

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/scrypster/muninndb/internal/auth"
	"github.com/scrypster/muninndb/internal/storage"
	"github.com/scrypster/muninndb/internal/stream"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var ErrClusterUnavailable = errors.New("cluster has no healthy write authority")
var ErrNotLeader = errors.New("this node is not the cluster's Cortex; writes are accepted only on the Cortex")

type ErrorCode string

const (
	CodeInvalidArgument     ErrorCode = "invalid_argument"
	CodeUnauthenticated     ErrorCode = "unauthenticated"
	CodePermissionDenied    ErrorCode = "permission_denied"
	CodeNotFound            ErrorCode = "not_found"
	CodeConflict            ErrorCode = "conflict"
	CodeIdempotencyConflict ErrorCode = "idempotency_conflict"
	CodeClusterUnavailable  ErrorCode = "cluster_unavailable"
	CodeNotLeader           ErrorCode = "not_leader"
	CodeOverloaded          ErrorCode = "overloaded"
	CodeTooLarge            ErrorCode = "too_large"
	CodeInternal            ErrorCode = "internal"
)

const (
	MBPCodeEngramNotFound       uint16 = 4001
	MBPCodeVaultNotFound        uint16 = 4002
	MBPCodeInvalidEngram        uint16 = 4003
	MBPCodeIdempotencyViolation uint16 = 4004
	MBPCodeInvalidAssociation   uint16 = 4005
	MBPCodeSubscriptionNotFound uint16 = 4006
	MBPCodeAuthFailed           uint16 = 4010
	MBPCodeVaultForbidden       uint16 = 4011
	MBPCodeRateLimited          uint16 = 4012
	MBPCodeMaxResultsExceeded   uint16 = 4013
	MBPCodeNotCortex            uint16 = 4015
	MBPCodeCASConflict          uint16 = 4016
	MBPCodeStorageError         uint16 = 5001
	MBPCodeShardUnavailable     uint16 = 5004
	MBPCodeInternal             uint16 = 5005
)

const (
	MCPCodeParseError     = -32700
	MCPCodeInvalidRequest = -32600
	MCPCodeMethodNotFound = -32601
	MCPCodeInvalidParams  = -32602
	MCPCodeInternal       = -32000
	MCPCodeUnauthorized   = -32001
	MCPCodeNotLeader      = -32002
	MCPCodeNotFound       = -32004
	MCPCodeConflict       = -32009
	MCPCodeOverloaded     = -32029
)

type Error struct {
	Code       ErrorCode
	Message    string
	Cause      error
	RetryAfter time.Duration
	LeaderID   string
	LeaderAddr string
	Fields     []string
}

func (e *Error) Error() string {
	if e.Message != "" {
		return e.Message
	}
	if e.Cause != nil {
		return e.Cause.Error()
	}
	return string(e.Code)
}

func (e *Error) Unwrap() error {
	return e.Cause
}

func NewError(code ErrorCode, msg string) *Error {
	return &Error{Code: code, Message: msg}
}

func WrapError(code ErrorCode, msg string, cause error) *Error {
	return &Error{Code: code, Message: msg, Cause: cause}
}

func InvalidArgument(msg string, fields ...string) *Error {
	return &Error{Code: CodeInvalidArgument, Message: msg, Fields: fields}
}

func NotFound(msg string, cause error) *Error {
	return &Error{Code: CodeNotFound, Message: msg, Cause: cause}
}

func Conflict(msg string, cause error) *Error {
	return &Error{Code: CodeConflict, Message: msg, Cause: cause}
}

func Overloaded(msg string, retryAfter time.Duration, cause error) *Error {
	return &Error{Code: CodeOverloaded, Message: msg, RetryAfter: retryAfter, Cause: cause}
}

type leaderInfoProvider interface {
	LeaderInfo() (role, leaderID, leaderAddr string)
}

type appErrorProvider interface {
	AppError() *Error
}

type notFoundMarker interface {
	NotFound() bool
}

type invalidArgumentMarker interface {
	InvalidArgument() bool
}

type conflictMarker interface {
	Conflict() bool
}

func Classify(err error) *Error {
	if err == nil {
		return nil
	}
	var appErr *Error
	if errors.As(err, &appErr) {
		return appErr
	}
	var provider appErrorProvider
	if errors.As(err, &provider) {
		if converted := provider.AppError(); converted != nil {
			return converted
		}
	}
	var overload *stream.OverloadError
	if errors.As(err, &overload) {
		return &Error{
			Code:       CodeOverloaded,
			Message:    overload.Error(),
			Cause:      err,
			RetryAfter: overload.RetryAfter,
		}
	}
	if errors.Is(err, stream.ErrOverloaded) {
		return &Error{
			Code:       CodeOverloaded,
			Message:    err.Error(),
			Cause:      err,
			RetryAfter: stream.DefaultRetryAfter,
		}
	}
	if errors.Is(err, ErrClusterUnavailable) {
		return WrapError(CodeClusterUnavailable, ErrClusterUnavailable.Error(), err)
	}
	var leader leaderInfoProvider
	if errors.As(err, &leader) {
		_, leaderID, leaderAddr := leader.LeaderInfo()
		return &Error{
			Code:       CodeNotLeader,
			Message:    err.Error(),
			Cause:      err,
			LeaderID:   leaderID,
			LeaderAddr: leaderAddr,
		}
	}
	if errors.Is(err, ErrNotLeader) {
		return WrapError(CodeNotLeader, err.Error(), err)
	}
	var nf notFoundMarker
	if errors.As(err, &nf) && nf.NotFound() {
		return &Error{Code: CodeNotFound, Message: err.Error(), Cause: err}
	}
	var ia invalidArgumentMarker
	if errors.As(err, &ia) && ia.InvalidArgument() {
		return &Error{Code: CodeInvalidArgument, Message: err.Error(), Cause: err}
	}
	var cf conflictMarker
	if errors.As(err, &cf) && cf.Conflict() {
		return &Error{Code: CodeConflict, Message: err.Error(), Cause: err}
	}
	switch {
	case errors.Is(err, auth.ErrAdminNotFound),
		errors.Is(err, auth.ErrCapabilityNotFound),
		errors.Is(err, storage.ErrNotFound),
		errors.Is(err, pebble.ErrNotFound):
		return &Error{Code: CodeNotFound, Message: err.Error(), Cause: err}
	case errors.Is(err, storage.ErrAssocRelTypeCollision):
		return &Error{Code: CodeConflict, Message: err.Error(), Cause: err}
	case errors.Is(err, auth.ErrKeyNoLongerValid),
		errors.Is(err, auth.ErrVaultNoLongerPublic),
		errors.Is(err, auth.ErrSessionInvalid),
		errors.Is(err, auth.ErrSessionExpired),
		errors.Is(err, auth.ErrSessionRevoked),
		errors.Is(err, stream.ErrAuthRevoked):
		return &Error{Code: CodeUnauthenticated, Message: err.Error(), Cause: err}
	default:
		return &Error{Code: CodeInternal, Message: err.Error(), Cause: err}
	}
}

type RESTErrorMapping struct {
	HTTPStatus int
	WireCode   uint16
	Message    string
	Headers    http.Header
}

func ToREST(err error) RESTErrorMapping {
	ae := Classify(err)
	if ae == nil {
		return RESTErrorMapping{HTTPStatus: http.StatusOK}
	}
	headers := make(http.Header)
	switch ae.Code {
	case CodeInvalidArgument:
		return RESTErrorMapping{HTTPStatus: http.StatusBadRequest, WireCode: MBPCodeInvalidEngram, Message: ae.Error(), Headers: headers}
	case CodeUnauthenticated:
		return RESTErrorMapping{HTTPStatus: http.StatusUnauthorized, WireCode: MBPCodeAuthFailed, Message: ae.Error(), Headers: headers}
	case CodePermissionDenied:
		return RESTErrorMapping{HTTPStatus: http.StatusForbidden, WireCode: MBPCodeVaultForbidden, Message: ae.Error(), Headers: headers}
	case CodeNotFound:
		return RESTErrorMapping{HTTPStatus: http.StatusNotFound, WireCode: MBPCodeEngramNotFound, Message: ae.Error(), Headers: headers}
	case CodeIdempotencyConflict:
		return RESTErrorMapping{HTTPStatus: http.StatusConflict, WireCode: MBPCodeIdempotencyViolation, Message: ae.Error(), Headers: headers}
	case CodeConflict:
		return RESTErrorMapping{HTTPStatus: http.StatusConflict, WireCode: MBPCodeInvalidAssociation, Message: ae.Error(), Headers: headers}
	case CodeClusterUnavailable:
		return RESTErrorMapping{HTTPStatus: http.StatusServiceUnavailable, WireCode: MBPCodeShardUnavailable, Message: ErrClusterUnavailable.Error(), Headers: headers}
	case CodeNotLeader:
		if ae.LeaderID != "" {
			headers.Set("X-Muninn-Cortex-Id", ae.LeaderID)
		}
		if ae.LeaderAddr != "" {
			headers.Set("X-Muninn-Cortex-Addr", ae.LeaderAddr)
			headers.Set("X-Muninn-Cortex", ae.LeaderAddr)
		} else if ae.LeaderID != "" {
			headers.Set("X-Muninn-Cortex", ae.LeaderID)
		}
		return RESTErrorMapping{HTTPStatus: http.StatusMisdirectedRequest, WireCode: MBPCodeNotCortex, Message: ae.Error(), Headers: headers}
	case CodeOverloaded:
		secs := int((ae.RetryAfter + time.Second - 1) / time.Second)
		if secs < 1 {
			secs = 1
		}
		headers.Set("Retry-After", strconv.Itoa(secs))
		return RESTErrorMapping{HTTPStatus: http.StatusTooManyRequests, WireCode: MBPCodeRateLimited, Message: ae.Error(), Headers: headers}
	case CodeTooLarge:
		return RESTErrorMapping{HTTPStatus: http.StatusRequestEntityTooLarge, WireCode: MBPCodeMaxResultsExceeded, Message: ae.Error(), Headers: headers}
	default:
		return RESTErrorMapping{HTTPStatus: http.StatusInternalServerError, WireCode: MBPCodeStorageError, Message: ae.Error(), Headers: headers}
	}
}

func ToMCP(err error) (int, string) {
	ae := Classify(err)
	if ae == nil {
		return 0, ""
	}
	switch ae.Code {
	case CodeInvalidArgument:
		return MCPCodeInvalidParams, ae.Error()
	case CodeUnauthenticated, CodePermissionDenied:
		return MCPCodeUnauthorized, ae.Error()
	case CodeNotFound:
		return MCPCodeNotFound, ae.Error()
	case CodeConflict, CodeIdempotencyConflict:
		return MCPCodeConflict, ae.Error()
	case CodeClusterUnavailable, CodeNotLeader:
		return MCPCodeNotLeader, ae.Error()
	case CodeOverloaded:
		return MCPCodeOverloaded, ae.Error()
	case CodeTooLarge:
		return MCPCodeInvalidParams, ae.Error()
	default:
		return MCPCodeInternal, ae.Error()
	}
}

func ToGRPC(err error) error {
	ae := Classify(err)
	if ae == nil {
		return nil
	}
	switch ae.Code {
	case CodeInvalidArgument:
		return status.Error(codes.InvalidArgument, ae.Error())
	case CodeUnauthenticated:
		return status.Error(codes.Unauthenticated, ae.Error())
	case CodePermissionDenied:
		return status.Error(codes.PermissionDenied, ae.Error())
	case CodeNotFound:
		return status.Error(codes.NotFound, ae.Error())
	case CodeConflict, CodeIdempotencyConflict:
		return status.Error(codes.Aborted, ae.Error())
	case CodeClusterUnavailable:
		return status.Error(codes.Unavailable, ErrClusterUnavailable.Error())
	case CodeNotLeader:
		return status.Error(codes.FailedPrecondition, ae.Error())
	case CodeOverloaded, CodeTooLarge:
		return status.Error(codes.ResourceExhausted, ae.Error())
	default:
		return status.Error(codes.Internal, ae.Error())
	}
}

func ToMBP(err error) (uint16, string) {
	ae := Classify(err)
	if ae == nil {
		return 0, ""
	}
	switch ae.Code {
	case CodeInvalidArgument:
		return MBPCodeInvalidEngram, ae.Error()
	case CodeUnauthenticated:
		return MBPCodeAuthFailed, ae.Error()
	case CodePermissionDenied:
		return MBPCodeVaultForbidden, ae.Error()
	case CodeNotFound:
		return MBPCodeEngramNotFound, ae.Error()
	case CodeIdempotencyConflict:
		return MBPCodeIdempotencyViolation, ae.Error()
	case CodeConflict:
		return MBPCodeCASConflict, ae.Error()
	case CodeClusterUnavailable:
		return MBPCodeShardUnavailable, ErrClusterUnavailable.Error()
	case CodeNotLeader:
		return MBPCodeNotCortex, ae.Error()
	case CodeOverloaded:
		return MBPCodeRateLimited, ae.Error()
	case CodeTooLarge:
		return MBPCodeMaxResultsExceeded, ae.Error()
	default:
		return MBPCodeStorageError, ae.Error()
	}
}

func FormatConflictMessage(canonical, alias string) string {
	return fmt.Sprintf("conflicting parameters: %q and %q were both provided with different values; specify only %q", canonical, alias, canonical)
}
