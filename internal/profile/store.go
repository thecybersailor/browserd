package profile

import (
	"context"
	"errors"
)

var ErrVersionConflict = errors.New("profile version changed; reopen the browser profile before saving")

type Store interface {
	Get(ctx context.Context, path string) (data []byte, version string, found bool, err error)
	Put(ctx context.Context, path string, data []byte, expectedVersion string) (newVersion string, err error)
}
