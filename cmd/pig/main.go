package main

import (
	"os"

	_ "github.com/Pi-in-Go/PiG/ai/all"
	"github.com/Pi-in-Go/PiG/coding/cli"
	_ "github.com/Pi-in-Go/PiG/coding/extension/host/lispcell" // builds Lisp extensions, which an embedding program of the extension host does not
)

// Ports packages/coding-agent/src/cli.ts

func main() {
	cli.Main(os.Args[1:], nil)
}
