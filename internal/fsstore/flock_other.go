//go:build !unix

package fsstore

import "os"

func flockLock(*os.File) error {
	return nil
}

func flockUnlock(*os.File) error {
	return nil
}

func isDirSyncUnsupported(error) bool {
	return true
}
