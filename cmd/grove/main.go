package main

import (
	"os"

	"github.com/provasign/grove/internal/cli"
	"github.com/provasign/grove/pkg/grove"
)

func main() {
	grove.LimitMemory()
	os.Exit(cli.Run(os.Args[1:]))
}
