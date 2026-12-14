//go:build !windows && !linux

package main

import "errors"

func newBackend(name string) (Backend, error) {
	return nil, errors.New("no screen backend for this system yet (use -backend fake to test)")
}
