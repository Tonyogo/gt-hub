//go:build windows

package client

import "context"

func watchResize(ctx context.Context, onResize func(cols, rows int)) {
	<-ctx.Done()
}
