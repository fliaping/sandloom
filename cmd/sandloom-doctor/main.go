package main

import (
	"os"

	"github.com/fliaping/sandloom/internal/doctor"
)

func main() {
	os.Exit(doctor.Run(os.Args[1:], os.Stdout))
}
