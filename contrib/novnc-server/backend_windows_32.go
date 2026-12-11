//go:build windows && !(amd64 || arm64)

package main

import "errors"

func newBackend(name string) (Backend, error) {
	return nil, errors.New("only 64 bit Windows is supported")
}
