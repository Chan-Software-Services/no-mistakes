//go:build !linux && !darwin

package git

import (
	"context"
	"errors"
)

// exchangeDirs exchanges two directories in one step, which this system has no
// call for. Tests set it.
var exchangeDirs = func(a, b string) error {
	return errors.ErrUnsupported
}

// syncTree writes everything below dir to disk. No conversion reaches it here,
// where exchangeDirs fails. Tests set it.
var syncTree = func(context.Context, string) error {
	return errors.ErrUnsupported
}
