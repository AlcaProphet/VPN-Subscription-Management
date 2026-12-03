//go:build !linux && !darwin

package restore

import "context"

func RunLocalCommand(context.Context, string, string) (string, error) {
	return "", ErrWindowUnavailable
}

func (s *Window) ListenLocal() (func() error, error) {
	return func() error { return nil }, nil
}
