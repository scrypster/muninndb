//go:build !linux && !darwin

package upgrade

import "errors"

func forceClone(src, dst string) error { return errors.New("forced cloning unavailable") }
