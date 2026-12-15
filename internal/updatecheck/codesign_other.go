//go:build !darwin

package updatecheck

import "context"

func verifyReleaseSignature(_ context.Context, _, _ string) error {
	return nil
}
