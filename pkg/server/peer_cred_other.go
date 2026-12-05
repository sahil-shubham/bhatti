//go:build !linux && !darwin

package server

import "errors"

func unixPeerUID(int) (uint32, error) {
	return 0, errors.ErrUnsupported
}
