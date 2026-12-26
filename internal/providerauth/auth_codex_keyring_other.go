//go:build !linux

package providerauth

import "context"

func readCodexKeyring(ctx context.Context, service, account string) ([]byte, Failure) {
	return readKeyring(ctx, service, account)
}
