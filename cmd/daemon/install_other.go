//go:build !windows

package main

import (
	"context"
	"io"
)

const defaultInstallDir = "."

// Only Windows has a service to install. Elsewhere, pairing is all there is.
func installService(context.Context, io.Writer) error { return nil }
