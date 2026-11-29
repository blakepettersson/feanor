//go:build !unix

package oci

import "os"

// private can't check here: Windows has no Unix mode or owner, and access is
// by ACL. The default directory is in the user's own profile; a --cache-dir
// is the operator's to choose.
func private(string, os.FileInfo) error { return nil }
