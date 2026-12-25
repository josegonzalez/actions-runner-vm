package types

import "errors"

var (
	// ErrInstanceNotFound means that a backend answered that an instance does
	// not exist. Backends must not use it when they could not find out.
	ErrInstanceNotFound = errors.New("instance not found")
	// ErrBackendNotFound means that a backend is not in the configuration.
	ErrBackendNotFound = errors.New("backend not found")
	// ErrProviderUnavailable means that a request to a provider failed in a way
	// that others would too, such as a connection error or a rate limit.
	ErrProviderUnavailable = errors.New("provider unavailable")
)
