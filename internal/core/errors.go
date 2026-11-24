package core

import "errors"

// ErrNotFound is returned by lookups (jobs, tokens, library entries) that
// match nothing. Callers compare with errors.Is.
var ErrNotFound = errors.New("not found")

// ErrInvalid wraps request validation failures; the API maps it to 400.
var ErrInvalid = errors.New("invalid request")
