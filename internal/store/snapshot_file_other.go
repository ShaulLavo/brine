//go:build !linux

package store

import "context"

func previewReadOwned(context.Context, string, int) ([]byte, error) { return nil, errHostOnly }
