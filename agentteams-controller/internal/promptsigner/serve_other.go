//go:build !linux

package promptsigner

import (
	"context"
	"errors"
)

func Serve(context.Context, string, string, string) error {
	return errors.New("prompt signer requires Linux Unix socket credentials")
}
