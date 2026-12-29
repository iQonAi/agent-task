//go:build linux

package main

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"unsafe"
)

// isTerminal reports whether f is a terminal, by asking the kernel for its
// terminal settings with an ioctl.
func isTerminal(f *os.File) bool {
	_, err := getTermios(f)
	return err == nil
}

// readHidden writes prompt to w and reads one line from the terminal f with
// echo turned off, then turns echo back on. A failure to turn echo back on
// is returned as the error. Ctrl-C at the prompt turns echo back on and
// exits with status 130, so the terminal is never left without echo.
func readHidden(f *os.File, w io.Writer, prompt string) (line []byte, err error) {
	old, err := getTermios(f)
	if err != nil {
		return nil, err
	}
	quiet := *old
	quiet.Lflag &^= syscall.ECHO
	if err := setTermios(f, &quiet); err != nil {
		return nil, err
	}
	defer func() {
		if rerr := setTermios(f, old); rerr != nil && err == nil {
			err = fmt.Errorf("turn terminal echo back on: %w", rerr)
		}
	}()
	interrupt := make(chan os.Signal, 1)
	signal.Notify(interrupt, os.Interrupt)
	done := make(chan struct{})
	defer func() {
		signal.Stop(interrupt)
		close(done)
	}()
	go func() {
		select {
		case <-interrupt:
			if err := setTermios(f, old); err != nil {
				fmt.Fprintf(w, "\nagent-task: turn terminal echo back on: %v\n", err)
			}
			fmt.Fprintln(w)
			os.Exit(130)
		case <-done:
		}
	}()
	fmt.Fprint(w, prompt)
	line, err = bufio.NewReader(f).ReadBytes('\n')
	fmt.Fprintln(w)
	if err != nil && err != io.EOF {
		return nil, err
	}
	return line, nil
}

// getTermios returns the terminal settings of f.
func getTermios(f *os.File) (*syscall.Termios, error) {
	var t syscall.Termios
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), syscall.TCGETS, uintptr(unsafe.Pointer(&t))); errno != 0 {
		return nil, errno
	}
	return &t, nil
}

// setTermios applies the terminal settings t to f.
func setTermios(f *os.File, t *syscall.Termios) error {
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), syscall.TCSETS, uintptr(unsafe.Pointer(t))); errno != 0 {
		return errno
	}
	return nil
}
