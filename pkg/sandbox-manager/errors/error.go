/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package errors

import (
	"errors"
	"fmt"
)

type ErrorCode string

const (
	ErrorNotFound            = ErrorCode("NotFound")
	ErrorNotAllowed          = ErrorCode("NotAllowed")
	ErrorInternal            = ErrorCode("Internal")
	ErrorConflict            = ErrorCode("Conflict")
	ErrorOperationInProgress = ErrorCode("OperationInProgress")
	ErrorUnknown             = ErrorCode("Unknown")
	ErrorBadRequest          = ErrorCode("BadRequest")
	ErrorQuotaExceeded       = ErrorCode("QuotaExceeded")
	ErrorUnavailable         = ErrorCode("Unavailable")
)

// ErrTemplateCacheUnavailable identifies a missing template cache without exposing backend errors.
var ErrTemplateCacheUnavailable = NewError(ErrorUnavailable, "template cache unavailable")

// ErrTemplateBuildUnsupported distinguishes a missing backend capability from a failed lookup.
var ErrTemplateBuildUnsupported = NewError(ErrorBadRequest, "template builds are not supported by this backend")

// Creation errors whose protocol messages differ from the backend diagnostic.
var (
	ErrVolumeConfigLookup       = NewError(ErrorInternal, "volume configuration lookup failed")
	ErrSourceNotFound           = NewError(ErrorNotFound, "sandbox source not found")
	ErrTemplateLookup           = NewError(ErrorInternal, "template lookup failed")
	ErrCheckpointLookup         = NewError(ErrorInternal, "checkpoint lookup failed")
	ErrUnsupportedName          = NewError(ErrorBadRequest, "source does not support explicit naming")
	ErrUnsupportedInplaceUpdate = NewError(ErrorBadRequest, "source does not support in-place updates")
)

type Error struct {
	Code    ErrorCode
	Message string
	cause   error
}

func (t *Error) Error() string {
	return fmt.Sprintf("%s: %s", t.Code, t.Message)
}

func NewError(code ErrorCode, format string, a ...any) *Error {
	return &Error{
		Code:    code,
		Message: fmt.Sprintf(format, a...),
	}
}

func WrapError(code ErrorCode, cause error, format string, a ...any) *Error {
	return &Error{
		Code:    code,
		Message: fmt.Sprintf(format, a...),
		cause:   cause,
	}
}

func (t *Error) Unwrap() error {
	return t.cause
}

// SandboxNetworkInstallError identifies the delivered instance whose network setup failed.
type SandboxNetworkInstallError struct {
	Namespace string
	Name      string
	Err       *Error
}

func (e *SandboxNetworkInstallError) Error() string { return e.Err.Error() }
func (e *SandboxNetworkInstallError) Unwrap() error { return e.Err }

func GetErrCode(err error) ErrorCode {
	var innerErr = &Error{}
	ok := errors.As(err, &innerErr)
	if !ok {
		return ErrorUnknown
	}
	return innerErr.Code
}
