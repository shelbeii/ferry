//go:build !windows && !linux && !darwin

package remote

import "errors"

func moveNewDownload(tmp, local string) error {
	return errors.ErrUnsupported
}
