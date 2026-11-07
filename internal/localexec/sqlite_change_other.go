//go:build !linux

package localexec

import "context"

func SQLiteChangeHelper(context.Context, SQLiteChangeCapabilities, []byte) (SQLiteChangeProcessResult, error) {
	return SQLiteChangeProcessResult{}, &Error{Kind: Invalid}
}
