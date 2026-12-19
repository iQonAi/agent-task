package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"

	"github.com/iQonAi/agent-task/internal/api"
	"github.com/iQonAi/agent-task/internal/client"
)

const (
	exitOK          = 0
	exitFailed      = 1
	exitBadInput    = 2
	exitUnreachable = 3
	exitInternal    = 5
)

// output writes a command's result to stdout and its error to stderr: as
// JSON by default, or as readable text when human is set (the --human flag).
type output struct {
	stdout io.Writer
	stderr io.Writer
	human  bool
}

// emit writes v to stdout as one line of JSON or, in human mode, calls text
// to write the readable form to stdout.
func (o *output) emit(v any, text func(w io.Writer) error) error {
	if o.human {
		return text(o.stdout)
	}
	return json.NewEncoder(o.stdout).Encode(v)
}

// fail writes err to stderr, as an api.ErrorBody in JSON mode or as one
// "agent-task: ..." line in human mode, and returns its exit code.
func (o *output) fail(err error) int {
	code, detail := classify(err)
	if o.human {
		fmt.Fprintf(o.stderr, "agent-task: %v\n", err)
		return code
	}
	if encErr := json.NewEncoder(o.stderr).Encode(api.ErrorBody{Error: detail}); encErr != nil {
		fmt.Fprintf(o.stderr, "agent-task: %v\n", err)
	}
	return code
}

// newFlagSet returns a flag set that hands parse errors back to its caller
// and prints nothing by itself; parseFlags decides what to print.
func newFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	return fs
}

// parseFlags parses args into fs. A bad flag becomes an input error. For -h
// it prints the flag usage to stderr and returns flag.ErrHelp.
func (o *output) parseFlags(fs *flag.FlagSet, args []string) error {
	err := fs.Parse(args)
	if errors.Is(err, flag.ErrHelp) {
		fs.SetOutput(o.stderr)
		fs.Usage()
		return err
	}
	if err != nil {
		return badInput("", "%v", err)
	}
	return nil
}

// parseFlagsOnly is parseFlags for a command that takes no positional
// arguments: any argument left after the flags is an input error.
func (o *output) parseFlagsOnly(fs *flag.FlagSet, args []string) error {
	if err := o.parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return badInput("", "unexpected argument %q (this command takes flags only)", fs.Arg(0))
	}
	return nil
}

// badInput returns an api.ValidationError for a problem with the command
// line: a bad flag, a missing argument, or a value that names nothing. field,
// when set, names the flag or argument at fault.
func badInput(field, format string, args ...any) error {
	return &api.ValidationError{Field: field, Message: fmt.Sprintf(format, args...)}
}

// classify maps err to the process exit code and the error detail printed
// for it. It is the only place that picks an exit code. Bad input and daemon
// 3xx and 4xx answers exit 2; a daemon socket that cannot be reached exits
// 3; failed doctor checks exit 1; a task that did not complete, a run that
// could not be recorded, daemon 5xx answers and every other error exit 5.
// Code 4 stays free for task-status results.
func classify(err error) (int, api.ErrorDetail) {
	var in *api.ValidationError
	var unreachable *client.UnreachableError
	var daemonErr *client.Error
	var notCompleted *taskNotCompletedError
	var indexFailed *indexFailedError
	switch {
	case errors.Is(err, errChecksFailed):
		return exitFailed, api.ErrorDetail{Code: "checks_failed", Message: err.Error()}
	case errors.As(err, &indexFailed):
		return exitInternal, api.ErrorDetail{Code: "index_failed", Message: err.Error()}
	case errors.As(err, &notCompleted):
		return exitInternal, api.ErrorDetail{Code: "task_not_completed", Message: err.Error()}
	case errors.As(err, &in):
		return exitBadInput, api.ErrorDetail{Code: "bad_input", Message: err.Error(), Field: in.Field}
	case errors.As(err, &unreachable):
		return exitUnreachable, api.ErrorDetail{Code: "daemon_unreachable", Message: err.Error()}
	case errors.As(err, &daemonErr):
		detail := api.ErrorDetail{Code: daemonErr.Code, Message: daemonErr.Message, Field: daemonErr.Field}
		if daemonErr.Status < 500 {
			return exitBadInput, detail
		}
		return exitInternal, detail
	default:
		return exitInternal, api.ErrorDetail{Code: "internal", Message: err.Error()}
	}
}
