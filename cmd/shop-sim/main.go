package main

import (
	"fmt"
	"os"

	"github.com/rudisstein/shop-sim/internal/cli"
)

func main() {
	if len(os.Args) < 2 {
		cli.Usage(os.Stdout)
		os.Exit(2)
	}

	var err error
	switch os.Args[1] {
	case "plan":
		err = cli.Plan(os.Args[2:], os.Stdout)
	case "variants":
		err = cli.Variants(os.Args[2:], os.Stdout)
	case "run", "load", "serve":
		err = cli.RunCommand(os.Args[1], os.Args[2:], os.Stdout)
	case "version", "--version", "-v":
		cli.PrintVersion(os.Stdout)
	case "help", "--help", "-h":
		cli.Usage(os.Stdout)
	default:
		fmt.Fprintf(os.Stderr, "shop-sim: unknown command %q\n\n", os.Args[1])
		cli.Usage(os.Stderr)
		os.Exit(2)
	}

	if err != nil {
		fmt.Fprintf(os.Stderr, "shop-sim: %v\n", err)
		os.Exit(1)
	}
}
