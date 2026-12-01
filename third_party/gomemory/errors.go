package memory

import "errors"

var (
	ErrInvalid       = errors.New("memory: invalid argument")
	ErrNotFound      = errors.New("memory: not found")
	ErrAlreadyExists = errors.New("memory: already exists")
	ErrCapability    = errors.New("memory: layer capability unavailable")
)
