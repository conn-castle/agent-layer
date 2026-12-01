//go:build !unix

package root

import "os"

func fileNodeIdentity(_ os.FileInfo) string {
	return ""
}
