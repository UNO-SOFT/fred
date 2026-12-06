// Copyright 2026 UNO-SOFT Ltd.
//
// SPDX-License-Identifier: AGPL-3.0

// childmain is a test helper: a standalone binary that runs the fred
// sandbox child (the "__sandbox-run" side). The sandbox tests build it so
// they can exercise the real Landlock child without depending on the
// progress of cmd/fred.
package main

import (
	"os"

	"github.com/UNO-SOFT/fred/internal/sandbox"
)

func main() {
	os.Exit(sandbox.RunChild())
}
