// Package registry resolves a model name and a version or alias to a concrete, ready model version.
package registry

import (
	"context"
	"errors"
)

// ErrNotFound means the registry has no such model, version or alias. Retrying will not help until
// someone registers it.
var ErrNotFound = errors.New("not found in the model registry")

// Resolved is a concrete model version.
type Resolved struct {
	Name    string
	Version string
	// URI is where the artifacts live (the registry's "source"), for the serving container to load.
	URI string
}

// Registry looks up model versions. Implementations must be safe for concurrent use.
type Registry interface {
	// Resolve returns the version for an exact version, or for an alias when version is empty.
	Resolve(ctx context.Context, name, version, alias string) (Resolved, error)
}
