//go:build !linux

package main

import (
	"errors"
	"io"
	"os"
)

// isTerminal reports false: the terminal check is only built for Linux, so
// other systems never show the hidden prompt.
func isTerminal(*os.File) bool { return false }

// readHidden is not available outside Linux.
func readHidden(*os.File, io.Writer, string) ([]byte, error) {
	return nil, errors.New("hidden prompt is only available on Linux")
}
