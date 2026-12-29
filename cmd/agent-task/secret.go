package main

import (
	"flag"
	"fmt"
	"io"
	"os"
)

// secretInput is the one way the CLI takes a secret: a --<name>-file flag
// whose value is a file path, or "-" for stdin. No flag takes the secret
// itself, so it never shows in shell history or the process list. A change
// to how secrets come in touches only this file.
type secretInput struct {
	flag  string
	value *string
}

// addSecretFlag registers the secret flag name on fs and returns its input.
func addSecretFlag(fs *flag.FlagSet, name, what string) *secretInput {
	return &secretInput{
		flag:  name,
		value: fs.String(name, "", "read the "+what+" from this file, or from stdin when the value is -"),
	}
}

// read returns the secret with one trailing newline removed. A path reads
// that file and "-" reads stdin; stdin is read only for "-", because a bare
// stdin read hangs when another program runs the CLI. With no value, read
// shows a hidden prompt on stderr when prompt is set and stdin is a
// terminal; otherwise the missing secret is bad input. An empty secret is
// bad input too.
func (in *secretInput) read(stderr io.Writer, prompt bool) ([]byte, error) {
	var data []byte
	var err error
	switch *in.value {
	case "":
		if !prompt || !isTerminal(os.Stdin) {
			return nil, badInput(in.flag, "--%s is required: give a file path, or - to read stdin", in.flag)
		}
		data, err = readHidden(os.Stdin, stderr, fmt.Sprintf("%s (input is hidden): ", in.flag))
		if err != nil {
			return nil, fmt.Errorf("read --%s from the terminal: %w", in.flag, err)
		}
	case "-":
		data, err = io.ReadAll(os.Stdin)
		if err != nil {
			return nil, badInput(in.flag, "read --%s from stdin: %v", in.flag, err)
		}
	default:
		data, err = os.ReadFile(*in.value)
		if err != nil {
			return nil, badInput(in.flag, "read --%s: %v", in.flag, err)
		}
	}
	data = trimTrailingNewline(data)
	if len(data) == 0 {
		return nil, badInput(in.flag, "--%s gave an empty secret", in.flag)
	}
	return data, nil
}
