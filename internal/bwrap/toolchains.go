package bwrap

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
)

const (
	CacheRoot              = "/cache"
	EnvsRoot               = "/envs"
	WorkspaceRoot          = "/workspace"
	HomeRoot               = "/home/sandbox"
	DefaultGoInstallRoot   = "/usr/local/go"
	DefaultRustShimDir     = "/usr/local/cargo/bin"
	DefaultRustupHome      = "/usr/local/rustup"
	PlatformPythonRuntime  = "/opt/agent-sandbox/python-runtime"
	PlatformRuntimePackage = "/opt/agent-sandbox/runtime"
)

// Toolchain describes one managed language environment inside a sandbox.
type Toolchain struct {
	Name             string
	Environment      map[string]string
	PathEntries      []string
	ReservedNames    []string
	ReservedPrefixes []string
	NeedsProcfs      bool
}

// ToolchainOptions carries deployment-wide registry/mirror/path settings.
type ToolchainOptions struct {
	IndexURL               string
	Registry               string
	Proxy                  string
	SumDB                  string
	RegistryURL            string
	MavenRepositoryURL     string
	JavaHome               string
	JVMMaxRAMBytes         int64
	LauncherDir            string
	PlatformPythonRuntime  string
	PlatformRuntimePackage string
}

// BuildToolchain builds one named toolchain matching Python toolchains.py 1:1.
func BuildToolchain(name string, opts ToolchainOptions) (Toolchain, error) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "python":
		env := map[string]string{
			"PIP_CACHE_DIR":                          "/cache/pip",
			"PIP_INDEX_URL":                          opts.IndexURL,
			"UV_INDEX_URL":                           opts.IndexURL,
			"UV_CACHE_DIR":                           "/cache/uv",
			"UV_PYTHON_DOWNLOADS":                    "never",
			"UV_PROJECT_ENVIRONMENT":                 "/workspace/.venv",
			"UV_TOOL_DIR":                            "/envs/uv-tools",
			"UV_TOOL_BIN_DIR":                        "/envs/uv-tools/bin",
			"PROTOCOL_BUFFERS_PYTHON_IMPLEMENTATION": "python",
			"PYTHONDONTWRITEBYTECODE":                "1",
			"PYTHONNOUSERSITE":                       "1",
		}
		if opts.PlatformRuntimePackage != "" {
			env["PYTHONPATH"] = opts.PlatformRuntimePackage
		}
		paths := make([]string, 0, 3)
		if opts.PlatformPythonRuntime != "" {
			paths = append(paths, opts.PlatformPythonRuntime+"/bin")
		}
		paths = append(paths, "/envs/uv-tools/bin", "/envs/python-venv/bin")
		return Toolchain{
			Name:             "python",
			Environment:      env,
			PathEntries:      paths,
			ReservedNames:    []string{"PROTOCOL_BUFFERS_PYTHON_IMPLEMENTATION", "PYTHONDONTWRITEBYTECODE", "PYTHONNOUSERSITE", "PYTHONPATH"},
			ReservedPrefixes: []string{"PIP_", "UV_"},
			NeedsProcfs:      false,
		}, nil

	case "node":
		return Toolchain{
			Name: "node",
			Environment: map[string]string{
				"npm_config_cache":         "/cache/npm",
				"npm_config_registry":      opts.Registry,
				"npm_config_prefix":        "/envs/npm-global",
				"npm_config_store_dir":     "/cache/pnpm",
				"PNPM_HOME":                "/envs/pnpm",
				"YARN_CACHE_FOLDER":        "/cache/yarn",
				"YARN_NPM_REGISTRY_SERVER": opts.Registry,
			},
			PathEntries:      []string{"/envs/npm-global/bin", "/envs/pnpm"},
			ReservedNames:    []string{"PNPM_HOME"},
			ReservedPrefixes: []string{"NPM_CONFIG_", "PNPM_", "YARN_"},
			NeedsProcfs:      false,
		}, nil

	case "go":
		sumdb := opts.SumDB
		if sumdb == "" {
			sumdb = "sum.golang.org"
		}
		return Toolchain{
			Name: "go",
			Environment: map[string]string{
				"GOMAXPROCS":  "4",
				"GOPATH":      "/envs/go",
				"GOMODCACHE":  "/cache/go/mod",
				"GOCACHE":     "/cache/go/build",
				"GOPROXY":     opts.Proxy,
				"GOSUMDB":     sumdb,
				"GOTOOLCHAIN": "local",
				"GOROOT":      DefaultGoInstallRoot,
			},
			PathEntries:      []string{"/envs/go/bin", DefaultGoInstallRoot + "/bin"},
			ReservedPrefixes: []string{"GO"},
			NeedsProcfs:      false,
		}, nil

	case "rust":
		env := map[string]string{
			"CARGO_HOME":       "/envs/cargo",
			"RUSTUP_HOME":      DefaultRustupHome,
			"CARGO_TARGET_DIR": "/cache/cargo-target",
			"CARGO_NET_RETRY":  "3",
		}
		if opts.RegistryURL != "" {
			env["CARGO_REGISTRIES_CRATES_IO_INDEX"] = opts.RegistryURL
		}
		paths := []string{"/envs/cargo/bin"}
		if opts.LauncherDir != "" {
			paths = append(paths, opts.LauncherDir)
		}
		paths = append(paths, DefaultRustShimDir)
		return Toolchain{
			Name:             "rust",
			Environment:      env,
			PathEntries:      paths,
			ReservedPrefixes: []string{"CARGO_", "RUSTUP_", "RUSTC_", "RUSTFLAGS"},
			NeedsProcfs:      opts.LauncherDir == "",
		}, nil

	case "java":
		env := map[string]string{
			"MAVEN_OPTS":       "-Dmaven.repo.local=/cache/maven",
			"GRADLE_USER_HOME": "/cache/gradle",
			"SBT_OPTS":         "-Dsbt.global.base=/envs/sbt",
		}
		if opts.MavenRepositoryURL != "" {
			env["MAVEN_MIRROR_URL"] = opts.MavenRepositoryURL
		}
		if opts.JavaHome != "" {
			env["JAVA_HOME"] = opts.JavaHome
		}
		if opts.JVMMaxRAMBytes > 0 {
			env["SANDBOX_JVM_MAX_RAM"] = strconv.FormatInt(opts.JVMMaxRAMBytes, 10)
		}
		paths := []string{"/envs/java/bin"}
		if opts.JavaHome != "" {
			paths = append(paths, opts.JavaHome+"/bin")
		}
		return Toolchain{
			Name:             "java",
			Environment:      env,
			PathEntries:      paths,
			ReservedNames:    []string{"MAVEN_OPTS", "GRADLE_USER_HOME", "SBT_OPTS", "MAVEN_MIRROR_URL", "SANDBOX_JVM_MAX_RAM"},
			ReservedPrefixes: []string{"JAVA_TOOL_OPTIONS", "_JAVA_OPTIONS", "CLASSPATH"},
			NeedsProcfs:      opts.JavaHome == "",
		}, nil

	default:
		return Toolchain{}, fmt.Errorf("unknown toolchain: %q", name)
	}
}

// ComposeEnvironment merges toolchain environments and PATH entries without duplicates.
func ComposeEnvironment(toolchains []Toolchain, basePath []string) (map[string]string, []string, error) {
	env := make(map[string]string)
	owner := make(map[string]string)
	seenPath := make(map[string]struct{})
	pathEntries := make([]string, 0, len(basePath)+8)
	addPath := func(entry string) {
		if entry == "" {
			return
		}
		if _, ok := seenPath[entry]; !ok {
			seenPath[entry] = struct{}{}
			pathEntries = append(pathEntries, entry)
		}
	}
	for _, tc := range toolchains {
		for k, v := range tc.Environment {
			if prev, exists := env[k]; exists && prev != v {
				return nil, nil, fmt.Errorf("toolchains %q and %q both define %s", owner[k], tc.Name, k)
			}
			env[k] = v
			owner[k] = tc.Name
		}
		for _, p := range tc.PathEntries {
			addPath(p)
		}
	}
	for _, p := range basePath {
		addPath(p)
	}
	return env, pathEntries, nil
}

// ReservedEnvironment returns uppercase reserved env names and prefixes across toolchains.
func ReservedEnvironment(toolchains []Toolchain) (map[string]struct{}, []string) {
	names := make(map[string]struct{})
	prefixSet := make(map[string]struct{})
	for _, tc := range toolchains {
		for _, n := range tc.ReservedNames {
			names[strings.ToUpper(n)] = struct{}{}
		}
		for k := range tc.Environment {
			names[strings.ToUpper(k)] = struct{}{}
		}
		for _, p := range tc.ReservedPrefixes {
			prefixSet[strings.ToUpper(p)] = struct{}{}
		}
	}
	prefixes := make([]string, 0, len(prefixSet))
	for p := range prefixSet {
		prefixes = append(prefixes, p)
	}
	sort.Strings(prefixes)
	return names, prefixes
}

func ToolchainsNeedingProcfs(toolchains []Toolchain) []string {
	out := make([]string, 0)
	for _, tc := range toolchains {
		if tc.NeedsProcfs {
			out = append(out, tc.Name)
		}
	}
	return out
}

func ToolchainsUnavailableAt(features []string, toolchains []Toolchain) []string {
	for _, f := range features {
		if f == "private_procfs" {
			return []string{}
		}
	}
	return ToolchainsNeedingProcfs(toolchains)
}
