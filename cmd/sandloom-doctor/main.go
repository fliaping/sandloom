package main

import (
	"os"

	"github.com/fliaping/sandloom/internal/doctor"
	"github.com/fliaping/sandloom/internal/landlock"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "landlock-exec" {
		os.Exit(landlock.RunCLI(os.Args[2:]))
	}
	os.Exit(doctor.Run(os.Args[1:], os.Stdout))
}
