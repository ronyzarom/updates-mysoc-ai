//go:build !unix

package api

import "errors"

func diskOf(string) (uint64, int64, error) {
	return 0, 0, errors.New("free disk measurement unsupported on this platform")
}
