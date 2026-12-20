//go:build !linux

package main

import (
	"context"
	"fmt"
	"io"
)

const localUsage = ""

func runLocal(_ context.Context, _ []string, stderr io.Writer) int {
	_, _ = fmt.Fprintln(stderr, "seter local requires Linux")
	return 1
}

func runnerHelper(string, []string) (int, bool) {
	return 0, false
}
