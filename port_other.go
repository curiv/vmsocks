//go:build !windows

package main

import (
	"errors"
	"io"
	"os"
	"syscall"
)

func openSerial(spec string) (io.ReadWriteCloser, error) {
	return os.OpenFile(spec, os.O_RDWR, 0)
}

func errnoRep(err error) byte {
	switch {
	case errors.Is(err, syscall.ECONNREFUSED):
		return 5
	case errors.Is(err, syscall.ENETUNREACH):
		return 3
	case errors.Is(err, syscall.EHOSTUNREACH):
		return 4
	case errors.Is(err, syscall.ETIMEDOUT):
		return 6
	}
	return 0
}
