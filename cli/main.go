package main

import (
	"errors"
	"fmt"
	"os"

	"github.com/dianwen/kata/cli/cmd"
)

func main() {
	err := cmd.Execute()
	if err == nil {
		return
	}
	// kata exec mirrors the remote command's exit code; its stderr was
	// already relayed, so there is nothing to print.
	var exitErr *cmd.ExitError
	if errors.As(err, &exitErr) {
		code := exitErr.Code
		if code < 1 || code > 255 {
			code = 1
		}
		os.Exit(code)
	}
	fmt.Fprintf(os.Stderr, "Error: %v\n", err)
	os.Exit(1)
}
