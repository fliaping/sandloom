package bwrap

import (
	"fmt"
	"strings"
)

const missingMarker = "sandbox-tool-missing:"

type launchCheck struct {
	binaries []string
	launch   string
}

var launchChecks = map[string]launchCheck{
	"python":     {binaries: []string{"python3"}, launch: "python3 -c 'print(6 * 7)'"},
	"node":       {binaries: []string{"node"}, launch: "node -e 'console.log(6 * 7)'"},
	"go":         {binaries: []string{"go"}, launch: "go version"},
	"rust":       {binaries: []string{"rustc", "cargo"}, launch: "rustc --version && cargo --version"},
	"java":       {binaries: []string{"javac", "java"}, launch: "javac -version && java -version"},
	"typescript": {binaries: []string{"tsc", "node"}, launch: "tsc --version && node -e 'console.log(6 * 7)'"},
}

type ProbeResult struct {
	Status   string
	ExitCode *int
	Stdout   string
	Stderr   string
}

// ProbeToolchains executes launch probes for all configured toolchains (plus typescript when node is present).
func ProbeToolchains(
	configured []string,
	run func(execID string, argv []string, timeoutSec int) (ProbeResult, error),
) map[string]map[string]any {
	names := append([]string{}, configured...)
	for _, n := range configured {
		if n == "node" {
			names = append(names, "typescript")
			break
		}
	}
	checks := make(map[string]map[string]any, len(names))
	for _, name := range names {
		spec, ok := launchChecks[name]
		if !ok {
			checks[name] = map[string]any{"status": "not_checked", "check": "launch"}
			continue
		}
		lines := make([]string, 0, len(spec.binaries)+2)
		lines = append(lines, "set -e")
		for _, bin := range spec.binaries {
			lines = append(lines, fmt.Sprintf("command -v %s >/dev/null 2>&1 || { echo '%s%s'; exit 127; }", bin, missingMarker, bin))
		}
		lines = append(lines, spec.launch)
		res, err := run("toolchain-"+name, []string{"/bin/sh", "-c", strings.Join(lines, "\n")}, 10)
		if err != nil {
			detail := err.Error()
			if len(detail) > 1000 {
				detail = detail[:1000]
			}
			checks[name] = map[string]any{"status": "failed", "check": "launch", "detail": detail}
			continue
		}
		output := strings.TrimSpace(res.Stdout + res.Stderr)
		status := "failed"
		exitCode := -1
		if res.ExitCode != nil {
			exitCode = *res.ExitCode
		}
		switch {
		case res.Status == "TIMED_OUT":
			status = "timed_out"
		case exitCode == 127 && strings.HasPrefix(output, missingMarker):
			status = "missing"
		case exitCode == 0:
			status = "available"
		}
		if len(output) > 1000 {
			output = output[:1000]
		}
		checks[name] = map[string]any{
			"status":    status,
			"check":     "launch",
			"exit_code": exitCode,
			"detail":    output,
		}
	}
	return checks
}
