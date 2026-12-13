package config

import (
	"testing"
)

func TestDefaultsAndEnvLoading(t *testing.T) {
	env := map[string]string{
		"AUTO_PORT0":                        "9090",
		"SANDBOX_INTERNAL_TOKEN":            "secret-token-value",
		"SANDBOX_ISOLATION_LEVEL":           "standard",
		"SANDBOX_ISOLATION_REQUIRED_FEATURES": "pid_namespace",
		"SANDBOX_ISOLATION_OPTIONAL_FEATURES": "cgroup_namespace",
		"SANDBOX_TOOLCHAINS":                "python,go",
		"SANDBOX_READONLY_MOUNTS":           "/opt/tools, /usr/local/share",
		"SANDBOX_UID_START":                 "25000",
		"SANDBOX_UID_END":                   "26000",
		"SANDBOX_WORKER_CAPACITY":           "128",
		"SANDBOX_WORKSPACE_BACKEND":         "layerfs",
		"BLOBSTORE_ENDPOINT":                "http://minio:9000",
		"BLOBSTORE_BUCKET":                  "sandloom",
		"BLOBSTORE_BASE_PREFIX":             "/a/b/",
	}
	s, err := LoadFrom(func(k string) (string, bool) {
		v, ok := env[k]
		return v, ok
	})
	if err != nil {
		t.Fatalf("LoadFrom failed: %v", err)
	}
	if s.Port != 9090 {
		t.Fatalf("expected port 9090, got %d", s.Port)
	}
	if s.IsolationLevel != "standard" {
		t.Fatalf("expected standard, got %s", s.IsolationLevel)
	}
	if len(s.IsolationRequiredFeatures) != 1 || s.IsolationRequiredFeatures[0] != "pid_namespace" {
		t.Fatalf("unexpected required features: %v", s.IsolationRequiredFeatures)
	}
	if len(s.Toolchains) != 2 || s.Toolchains[1] != "go" {
		t.Fatalf("unexpected toolchains: %v", s.Toolchains)
	}
	if s.BlobStoreBasePrefix != "a/b/" {
		t.Fatalf("expected normalized prefix a/b/, got %q", s.BlobStoreBasePrefix)
	}
	if s.WorkspaceBackend != "layerfs" {
		t.Fatalf("expected layerfs, got %q", s.WorkspaceBackend)
	}
}

func TestValidationErrors(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
	}{
		{"bad_port", map[string]string{"SANDBOX_PORT": "notanint"}},
		{"bad_level", map[string]string{"SANDBOX_ISOLATION_LEVEL": "ultra"}},
		{"bad_network", map[string]string{"SANDBOX_NETWORK_MODE": "bridge"}},
		{"bad_cgroup", map[string]string{"SANDBOX_CGROUP_MODE": "always"}},
		{"bad_feature", map[string]string{"SANDBOX_ISOLATION_REQUIRED_FEATURES": "nonexistent"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := LoadFrom(func(k string) (string, bool) {
				v, ok := tc.env[k]
				return v, ok
			})
			if err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
		})
	}
}
