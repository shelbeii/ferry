//go:build !windows

package engine

import "os"

func openAuditSnapshot(path string) (*os.File, error) { return os.Open(path) }
