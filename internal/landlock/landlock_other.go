//go:build !linux

package landlock

import (
	"errors"
	"fmt"
	"os"
)

type Spec struct {
	ROPaths         []string          `json:"ro_paths"`
	RWPaths         []string          `json:"rw_paths"`
	Cwd             string            `json:"cwd"`
	Env             map[string]string `json:"env"`
	NetworkIsolated bool              `json:"network_isolated"`
	Argv            []string          `json:"argv"`
}

func ABIVersion() int { return 0 }

func EnforceAndExec(_ Spec) error {
	return errors.New("landlock requires Linux")
}

func RunCLI(_ []string) int {
	_, _ = fmt.Fprintln(os.Stderr, "landlock-exec requires Linux")
	return 126
}
