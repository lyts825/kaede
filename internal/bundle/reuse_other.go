//go:build !windows

package bundle

import "context"

func sameBundle(context.Context, string, string) bool { return false }
