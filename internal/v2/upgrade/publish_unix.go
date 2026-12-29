//go:build unix && !linux && !darwin

package upgrade

import "errors"

func publish(from, to string) error { return errors.New("exclusive atomic rename unavailable") }
