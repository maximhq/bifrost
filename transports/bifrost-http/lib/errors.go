package lib

import (
	"errors"
	"fmt"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/livestore"
)

// Thin wrapper, keeping it here since it is exported
func NormalizeJSONErrorStatus(code int) int {
	return schemas.NormalizeJSONErrorStatus(code)
}

var ErrNotFound = errors.New("not found")
var ErrAlreadyExists = errors.New("already exists")

// ErrNoConfigStore is returned by a configuration write when the config store is disabled:
// configuration then comes only from config.json and changes only on a restart.
var ErrNoConfigStore = errors.New("config store not available")

// SavedNotAppliedError wraps a failure that came after the config store committed the change.
type SavedNotAppliedError struct {
	Err error
}

func (e *SavedNotAppliedError) Error() string { return e.Err.Error() }

func (e *SavedNotAppliedError) Unwrap() error { return e.Err }

// IsSavedNotApplied reports whether err says the store kept the change although a later step failed:
// memory did not take it (a *SavedNotAppliedError), or this node's runtime did not (a
// *NotAppliedError).
func IsSavedNotApplied(err error) bool {
	var saved *SavedNotAppliedError
	return errors.As(err, &saved) || IsNotApplied(err)
}

// NotAppliedError is a write that is saved and in memory but that this node could not rebuild its
// runtime from (a provider's instance, an MCP client's connection, a relay's endpoint, an agent's
// runtime, a model router, a plugin's instance): the runtime built before keeps serving, or none does when none was built yet.
// It is never a reason to undo the write. A route answers it as saved but not applied
// (IsSavedNotApplied); unlike a *SavedNotAppliedError, it says memory holds the change.
type NotAppliedError struct {
	Kind livestore.Kind
	ID   string // empty when a rebuild of every record of Kind failed for some of them
	Err  error
}

// Error says what is saved and why this node could not rebuild its runtime from it.
func (e *NotAppliedError) Error() string {
	if e.ID == "" {
		return fmt.Sprintf("%s records are saved, but this node could not apply all of them to its runtime: %v", e.Kind, e.Err)
	}
	return fmt.Sprintf("%s %q is saved, but this node could not apply it to its runtime: %v", e.Kind, e.ID, e.Err)
}

// Unwrap returns the build's error.
func (e *NotAppliedError) Unwrap() error { return e.Err }

// IsNotApplied reports whether err is, or wraps, a *NotAppliedError.
func IsNotApplied(err error) bool {
	var notApplied *NotAppliedError
	return errors.As(err, &notApplied)
}

// NotApplied wraps err, a failed rebuild of the runtime of kind named id, as a *NotAppliedError; nil
// stays nil.
func NotApplied(kind livestore.Kind, id string, err error) error {
	if err == nil {
		return nil
	}
	return &NotAppliedError{Kind: kind, ID: id, Err: err}
}

// ErrInvalidPluginConfig wraps a plugin config refused before the plugin is loaded, so callers
// can tell a config the caller got wrong apart from a failure to load a valid one.
var ErrInvalidPluginConfig = errors.New("invalid plugin config")
