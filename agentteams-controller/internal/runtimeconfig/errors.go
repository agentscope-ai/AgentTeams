package runtimeconfig

import "strings"

// Shared write-plane error types for runtimes whose configuration is a
// controller-owned storage object rather than a worker-local file
// (deepseek-harness and pi read and write the MemberRuntimeConfig
// projection; openclaw and hermes keep their own file-plane types). The
// server layer maps these to the same HTTP shapes as the local types:
//
//	UnknownFieldsError     -> 422 unknown_field   {"fields":[...]}
//	ValidationError        -> 422 invalid_value   {"key":...,"detail":...}
//	StaleRevisionError     -> 409 stale_rev       {"current":...,"expected":...}
//	NoWritableKeysError    -> 422 no_writable_keys{"unsupported":[...]}
//	ConfigFileMissingError -> 502 <op>: <detail>

// UnknownFieldsError lists submitted keys the runtime's surface does not
// declare.
type UnknownFieldsError struct{ Fields []string }

func (e *UnknownFieldsError) Error() string {
	return "undeclared config keys: " + strings.Join(e.Fields, ", ")
}

// ValidationError is a 422-class rejection: the key is declared but the
// submitted value fails validation.
type ValidationError struct {
	Key string
	Err error
}

func (e *ValidationError) Error() string { return "key " + e.Key + ": " + e.Err.Error() }

func (e *ValidationError) Unwrap() error { return e.Err }

// StaleRevisionError reports an if-rev mismatch: the on-storage document
// changed between the caller's read and write.
type StaleRevisionError struct{ Current, Expected string }

func (e *StaleRevisionError) Error() string {
	return "runtime configuration changed since it was read (stale if-rev); re-read and retry"
}

// NoWritableKeysError lists every submitted key the write skipped.
type NoWritableKeysError struct{ Unsupported []UnsupportedKey }

func (e *NoWritableKeysError) Error() string {
	return "no writable keys: every submitted key was unsupported"
}

// ConfigFileMissingError means the worker's runtime configuration object
// does not exist or is not readable; the controller must not guess.
type ConfigFileMissingError struct{ Worker string }

func (e *ConfigFileMissingError) Error() string {
	return "worker " + e.Worker + " has no readable runtime configuration"
}
