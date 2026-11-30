package app

import (
	"errors"

	"nodeshell/internal/apperror"
)

// errBackendNotInitialised is returned by bound methods until startup has
// wired the domain services, so the frontend never sees a fake success.
var errBackendNotInitialised = errors.New("nodeshell: backend not initialised")

// appError is one bound-method failure with a code from internal/apperror, so
// the frontend can branch on the code instead of matching message text.
type appError struct {
	code    string
	message string
}

func (e *appError) Error() string     { return e.message }
func (e *appError) ErrorCode() string { return e.code }

// Ensure apperror is referenced for appError.ErrorCode.
var _ apperror.Coded = (*appError)(nil)
