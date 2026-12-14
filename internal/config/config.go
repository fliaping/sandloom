package config

import (
	"bufio"
	"encoding/json"
	"fmt"
	"math"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/fliaping/sandloom/pkg/spi"
)

var (
	supportedFeatures   = map[string]struct{}{"pid_namespace": {}, "cgroup_namespace": {}}
	supportedToolchains = map[string]struct{}{"go": {}, "java": {}, "node": {}, "python": {}, "rust": {}}
	validEnvironments   = map[string]struct{}{"local": {}, "staging": {}, "prod": {}}
)

// Settings mirrors every SANDBOX_* / BLOBSTORE_* / AUTO_PORT0 configuration variable.
type Settings struct {
	Host                       string
	Port                       int
	AdvertiseHost              string
	AdvertiseScheme            string
	InternalToken              string
	ProfileID                  string
	ProfileHash                string
	IsolationLevel             string
	IsolationRequiredFeatures  []string
	IsolationOptionalFeatures  []string
	NetworkMode                string
	ExecutionBackend           string
	WorkerCapacity             int
	HeartbeatIntervalSeconds   float64
	HeartbeatTTLSeconds        int
	StartupLogPath             string
	DatabaseURL                string
	DatabaseAutoDDL            *bool
	MetadataBackend            string
	MySQLConnectTimeoutSeconds int
	MySQLPoolRecycleSeconds    int
	RegistryBackend            string
	RegistryNamespace          string
	RedisURL                   string
	LocalRoot                  string
	SharedRoot                 string
	WorkspaceBackend           string
	LayerfsBinary              string
	LayerfsHomeRoot            string
	LayerfsStore               string
	LayerfsPostgresURL         string
	LayerfsPostgresUser        string
	LayerfsPostgresPassword    string
	UIDStart                   int
	UIDEnd                     int
	IdleTTLSeconds             int
	OrphanReleaseGraceSeconds  int
	OrphanRunningGraceSeconds  int
	OrphanReaperBatchSize      int
	MaintenanceIntervalSeconds float64
	SuspendedRetentionSeconds  int
	SuspendSnapshot            string
	OrphanDormantDirTTLSeconds int
	DiskHighWatermarkPercent   int
	MinFreeBytes               int64
	BubblewrapPath             string
	SetprivPath                string
	PrlimitPath                string
	BashPath                   string
	BubblewrapMinVersion       string
	TmpfsBytes                 int64
	CPUSeconds                 int
	MaxProcesses               int
	CgroupMode                 string
	CPUQuota                   float64
	MemoryLimitBytes           int64
	PIDsLimit                  int
	WorkerMemoryReserveBytes   int64
	AddressSpaceLimitBytes     int64
	JVMMaxRAMFromLimit         bool
	SupervisorIntervalSeconds  float64
	DiskLimitBytes             int64
	DiskCheckIntervalSeconds   float64
	IOReadBPS                  int64
	IOWriteBPS                 int64
	IOReadIOPS                 int64
	IOWriteIOPS                int64
	IODevice                   string
	MaxOpenFiles               int
	MaxFileSizeBytes           int64
	MaxOutputBytes             int64
	MaxParallelExecsPerSandbox int
	TelemetrySink              string
	CredentialBroker           string
	MaxFileAPIBytes            int64
	MaxListEntries             int
	DefaultTimeoutSeconds      int
	TerminateGraceSeconds      float64
	ReadonlyMounts             []string
	HTTPProxies                []string
	NoProxy                    string
	EgressDeniedAddresses      []string
	EgressAllowedLiterals      []string
	PythonIndexURL             string
	NPMRegistry                string
	GoProxy                    string
	GoSumDB                    string
	CargoRegistryURL           string
	MavenRepositoryURL         string
	JavaHome                   string
	RustLauncherDir            string
	Toolchains                 []string
	MCPAllowedHosts            []string
	BlobStoreEndpoint          string
	BlobStoreBucket            string
	BlobStoreBasePrefix        string
	BlobStoreRegion            string
	ObjectStoreBackend         string
	TemplateRoot               string
	TemplateCacheMaxBytes      *int64
	TemplateMaxExtractBytes    int64
	TemplateMaxArchiveBytes    int64
	TemplateSnapshotMaxEntries int
	TemplateSnapshotMaxDepth   int
	TemplateSnapshotTimeoutSec float64
}

// Defaults returns a Settings struct populated with exact Sandloom defaults.
func Defaults() *Settings {
	hostname, err := os.Hostname()
	if err != nil || hostname == "" {
		hostname = "localhost"
	}
	port := 8080
	if raw := strings.TrimSpace(os.Getenv("AUTO_PORT0")); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil {
			port = v
		}
	}
	return &Settings{
		Host:                       "0.0.0.0",
		Port:                       port,
		AdvertiseHost:              hostname,
		AdvertiseScheme:            "http",
		InternalToken:              "",
		ProfileID:                  "coding-default",
		ProfileHash:                "bubblewrap-0.11.2-generic-v12",
		IsolationLevel:             "auto",
		IsolationRequiredFeatures:  []string{},
		IsolationOptionalFeatures:  []string{},
		NetworkMode:                "host",
		ExecutionBackend:           "bubblewrap",
		WorkerCapacity:             32,
		HeartbeatIntervalSeconds:   10.0,
		HeartbeatTTLSeconds:        30,
		StartupLogPath:             "/tmp/agent-sandbox-startup.log",
		DatabaseURL:                "",
		DatabaseAutoDDL:            nil,
		MetadataBackend:            "auto",
		MySQLConnectTimeoutSeconds: 10,
		MySQLPoolRecycleSeconds:    300,
		RegistryBackend:            "memory",
		RegistryNamespace:          "agent-sandbox",
		RedisURL:                   "redis://127.0.0.1:6379/0",
		LocalRoot:                  "/var/lib/agent-sandbox/sandboxes",
		SharedRoot:                 "",
		WorkspaceBackend:           "",
		LayerfsBinary:              "/opt/layerfs/bin/layerfs",
		LayerfsHomeRoot:            "/var/lib/agent-sandbox/layerfs",
		LayerfsStore:               "sandloom",
		UIDStart:                   20000,
		UIDEnd:                     59999,
		IdleTTLSeconds:             1800,
		OrphanReleaseGraceSeconds:  300,
		OrphanRunningGraceSeconds:  60,
		OrphanReaperBatchSize:      100,
		MaintenanceIntervalSeconds: 60.0,
		SuspendedRetentionSeconds:  30 * 24 * 3600,
		SuspendSnapshot:            "auto",
		OrphanDormantDirTTLSeconds: 24 * 3600,
		DiskHighWatermarkPercent:   90,
		MinFreeBytes:               1073741824,
		BubblewrapPath:             "/usr/bin/bwrap",
		SetprivPath:                "/usr/bin/setpriv",
		PrlimitPath:                "/usr/bin/prlimit",
		BashPath:                   "/bin/bash",
		BubblewrapMinVersion:       "0.11.2",
		TmpfsBytes:                 536870912,
		CPUSeconds:                 300,
		MaxProcesses:               64,
		CgroupMode:                 "auto",
		CPUQuota:                   2.0,
		MemoryLimitBytes:           2147483648,
		PIDsLimit:                  512,
		WorkerMemoryReserveBytes:   268435456,
		AddressSpaceLimitBytes:     8589934592,
		JVMMaxRAMFromLimit:         true,
		SupervisorIntervalSeconds:  0.1,
		DiskLimitBytes:             10737418240,
		DiskCheckIntervalSeconds:   2.0,
		IOReadBPS:                  268435456,
		IOWriteBPS:                 268435456,
		IOReadIOPS:                 0,
		IOWriteIOPS:                0,
		IODevice:                   "",
		MaxOpenFiles:               512,
		MaxFileSizeBytes:           1073741824,
		MaxOutputBytes:             8388608,
		MaxParallelExecsPerSandbox: 16,
		TelemetrySink:              "",
		CredentialBroker:           "disabled",
		MaxFileAPIBytes:            33554432,
		MaxListEntries:             1000,
		DefaultTimeoutSeconds:      300,
		TerminateGraceSeconds:      5.0,
		ReadonlyMounts:             []string{"/usr", "/bin", "/sbin", "/lib", "/lib64", "/etc"},
		HTTPProxies:                []string{},
		NoProxy:                    "127.0.0.1,localhost,::1",
		EgressDeniedAddresses:      []string{},
		EgressAllowedLiterals:      []string{},
		PythonIndexURL:             "https://pypi.org/simple/",
		NPMRegistry:                "https://registry.npmjs.org",
		GoProxy:                    "https://proxy.golang.org,direct",
		GoSumDB:                    "sum.golang.org",
		CargoRegistryURL:           "",
		MavenRepositoryURL:         "",
		JavaHome:                   "",
		RustLauncherDir:            "",
		Toolchains:                 []string{"python", "node"},
		MCPAllowedHosts:            []string{"localhost", "localhost:*", "127.0.0.1", "127.0.0.1:*", "test"},
		BlobStoreEndpoint:          os.Getenv("BLOBSTORE_ENDPOINT"),
		BlobStoreBucket:            os.Getenv("BLOBSTORE_BUCKET"),
		BlobStoreBasePrefix:        NormalizePrefix(envDefault("BLOBSTORE_BASE_PREFIX", "agent-sandbox/")),
		BlobStoreRegion:            envDefault("BLOBSTORE_REGION", "us-east-1"),
		ObjectStoreBackend:         "s3",
		TemplateRoot:               "",
		TemplateCacheMaxBytes:      nil,
		TemplateMaxExtractBytes:    8589934592,
		TemplateMaxArchiveBytes:    4294967296,
		TemplateSnapshotMaxEntries: 200000,
		TemplateSnapshotMaxDepth:   128,
		TemplateSnapshotTimeoutSec: 600.0,
	}
}

// ValidationError carries only field name and error type (never echoing secret values).
type ValidationError struct {
	Field string
	Type  string
	Msg   string
}

func (e *ValidationError) Error() string {
	return fmt.Sprintf("%s: %s", e.Field, e.Msg)
}

// Load parses .env (if present) and environment variables into Settings and validates them.
func Load() (*Settings, error) {
	dotenv := loadDotEnv(".env")
	lookup := func(key string) (string, bool) {
		if v, ok := os.LookupEnv(key); ok {
			return v, true
		}
		if v, ok := dotenv[key]; ok {
			return v, true
		}
		return "", false
	}
	return LoadFrom(lookup)
}

// LoadFrom loads settings from a custom env lookup function (for testing).
func LoadFrom(lookup func(string) (string, bool)) (*Settings, error) {
	s := Defaults()
	if v, ok := lookup("AUTO_PORT0"); ok && strings.TrimSpace(v) != "" {
		if p, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			s.Port = p
		}
	}
	if v, ok := lookup("BLOBSTORE_ENDPOINT"); ok {
		s.BlobStoreEndpoint = v
	}
	if v, ok := lookup("BLOBSTORE_BUCKET"); ok {
		s.BlobStoreBucket = v
	}
	if v, ok := lookup("BLOBSTORE_BASE_PREFIX"); ok {
		s.BlobStoreBasePrefix = NormalizePrefix(v)
	}
	if v, ok := lookup("BLOBSTORE_REGION"); ok && strings.TrimSpace(v) != "" {
		s.BlobStoreRegion = v
	}

	str := func(env string, dst *string) {
		if v, ok := lookup("SANDBOX_" + env); ok {
			*dst = v
		}
	}
	var firstErr error
	setErr := func(field, typ, msg string) {
		if firstErr == nil {
			firstErr = &ValidationError{Field: field, Type: typ, Msg: msg}
		}
	}
	parseInt := func(env, field string, dst *int) {
		if v, ok := lookup("SANDBOX_" + env); ok {
			n, err := strconv.Atoi(strings.TrimSpace(v))
			if err != nil {
				setErr(field, "int_parsing", "invalid integer")
				return
			}
			*dst = n
		}
	}
	parseInt64 := func(env, field string, dst *int64) {
		if v, ok := lookup("SANDBOX_" + env); ok {
			n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			if err != nil {
				setErr(field, "int_parsing", "invalid integer")
				return
			}
			*dst = n
		}
	}
	parseOptInt64 := func(env, field string, dst **int64) {
		if v, ok := lookup("SANDBOX_" + env); ok {
			t := strings.TrimSpace(v)
			if t == "" {
				*dst = nil
				return
			}
			n, err := strconv.ParseInt(t, 10, 64)
			if err != nil {
				setErr(field, "int_parsing", "invalid integer")
				return
			}
			*dst = &n
		}
	}
	parseFloat := func(env, field string, dst *float64) {
		if v, ok := lookup("SANDBOX_" + env); ok {
			f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
			if err != nil {
				setErr(field, "float_parsing", "invalid float")
				return
			}
			*dst = f
		}
	}
	parseBool := func(env, field string, dst *bool) {
		if v, ok := lookup("SANDBOX_" + env); ok {
			b, ok := parseBoolValue(v)
			if !ok {
				setErr(field, "bool_parsing", "invalid boolean")
				return
			}
			*dst = b
		}
	}
	parseOptBool := func(env, field string, dst **bool) {
		if v, ok := lookup("SANDBOX_" + env); ok {
			t := strings.TrimSpace(v)
			if t == "" {
				*dst = nil
				return
			}
			b, ok := parseBoolValue(t)
			if !ok {
				setErr(field, "bool_parsing", "invalid boolean")
				return
			}
			*dst = &b
		}
	}
	parseList := func(env string, dst *[]string) {
		if v, ok := lookup("SANDBOX_" + env); ok {
			*dst = SplitStringList(v)
		}
	}

	str("HOST", &s.Host)
	parseInt("PORT", "port", &s.Port)
	str("ADVERTISE_HOST", &s.AdvertiseHost)
	str("ADVERTISE_SCHEME", &s.AdvertiseScheme)
	str("INTERNAL_TOKEN", &s.InternalToken)
	str("PROFILE_ID", &s.ProfileID)
	str("PROFILE_HASH", &s.ProfileHash)
	str("ISOLATION_LEVEL", &s.IsolationLevel)
	parseList("ISOLATION_REQUIRED_FEATURES", &s.IsolationRequiredFeatures)
	parseList("ISOLATION_OPTIONAL_FEATURES", &s.IsolationOptionalFeatures)
	str("NETWORK_MODE", &s.NetworkMode)
	str("EXECUTION_BACKEND", &s.ExecutionBackend)
	parseInt("WORKER_CAPACITY", "worker_capacity", &s.WorkerCapacity)
	parseFloat("HEARTBEAT_INTERVAL_SECONDS", "heartbeat_interval_seconds", &s.HeartbeatIntervalSeconds)
	parseInt("HEARTBEAT_TTL_SECONDS", "heartbeat_ttl_seconds", &s.HeartbeatTTLSeconds)
	str("STARTUP_LOG_PATH", &s.StartupLogPath)
	str("DATABASE_URL", &s.DatabaseURL)
	parseOptBool("DATABASE_AUTO_DDL", "database_auto_ddl", &s.DatabaseAutoDDL)
	str("METADATA_BACKEND", &s.MetadataBackend)
	parseInt("MYSQL_CONNECT_TIMEOUT_SECONDS", "mysql_connect_timeout_seconds", &s.MySQLConnectTimeoutSeconds)
	parseInt("MYSQL_POOL_RECYCLE_SECONDS", "mysql_pool_recycle_seconds", &s.MySQLPoolRecycleSeconds)
	str("REGISTRY_BACKEND", &s.RegistryBackend)
	str("REGISTRY_NAMESPACE", &s.RegistryNamespace)
	str("REDIS_URL", &s.RedisURL)
	str("LOCAL_ROOT", &s.LocalRoot)
	str("SHARED_ROOT", &s.SharedRoot)
	s.SharedRoot = strings.TrimSpace(s.SharedRoot)
	str("WORKSPACE_BACKEND", &s.WorkspaceBackend)
	str("LAYERFS_BINARY", &s.LayerfsBinary)
	str("LAYERFS_HOME_ROOT", &s.LayerfsHomeRoot)
	str("LAYERFS_STORE", &s.LayerfsStore)
	str("LAYERFS_POSTGRES_URL", &s.LayerfsPostgresURL)
	str("LAYERFS_POSTGRES_USER", &s.LayerfsPostgresUser)
	str("LAYERFS_POSTGRES_PASSWORD", &s.LayerfsPostgresPassword)
	parseInt("UID_START", "uid_start", &s.UIDStart)
	parseInt("UID_END", "uid_end", &s.UIDEnd)
	parseInt("IDLE_TTL_SECONDS", "idle_ttl_seconds", &s.IdleTTLSeconds)
	parseInt("ORPHAN_RELEASE_GRACE_SECONDS", "orphan_release_grace_seconds", &s.OrphanReleaseGraceSeconds)
	parseInt("ORPHAN_RUNNING_GRACE_SECONDS", "orphan_running_grace_seconds", &s.OrphanRunningGraceSeconds)
	parseInt("ORPHAN_REAPER_BATCH_SIZE", "orphan_reaper_batch_size", &s.OrphanReaperBatchSize)
	parseFloat("MAINTENANCE_INTERVAL_SECONDS", "maintenance_interval_seconds", &s.MaintenanceIntervalSeconds)
	parseInt("SUSPENDED_RETENTION_SECONDS", "suspended_retention_seconds", &s.SuspendedRetentionSeconds)
	str("SUSPEND_SNAPSHOT", &s.SuspendSnapshot)
	parseInt("ORPHAN_DORMANT_DIR_TTL_SECONDS", "orphan_dormant_dir_ttl_seconds", &s.OrphanDormantDirTTLSeconds)
	parseInt("DISK_HIGH_WATERMARK_PERCENT", "disk_high_watermark_percent", &s.DiskHighWatermarkPercent)
	parseInt64("MIN_FREE_BYTES", "min_free_bytes", &s.MinFreeBytes)
	str("BUBBLEWRAP_PATH", &s.BubblewrapPath)
	str("SETPRIV_PATH", &s.SetprivPath)
	str("PRLIMIT_PATH", &s.PrlimitPath)
	str("BASH_PATH", &s.BashPath)
	str("BUBBLEWRAP_MIN_VERSION", &s.BubblewrapMinVersion)
	parseInt64("TMPFS_BYTES", "tmpfs_bytes", &s.TmpfsBytes)
	parseInt("CPU_SECONDS", "cpu_seconds", &s.CPUSeconds)
	parseInt("MAX_PROCESSES", "max_processes", &s.MaxProcesses)
	str("CGROUP_MODE", &s.CgroupMode)
	parseFloat("CPU_QUOTA", "cpu_quota", &s.CPUQuota)
	parseInt64("MEMORY_LIMIT_BYTES", "memory_limit_bytes", &s.MemoryLimitBytes)
	parseInt("PIDS_LIMIT", "pids_limit", &s.PIDsLimit)
	parseInt64("WORKER_MEMORY_RESERVE_BYTES", "worker_memory_reserve_bytes", &s.WorkerMemoryReserveBytes)
	parseInt64("ADDRESS_SPACE_LIMIT_BYTES", "address_space_limit_bytes", &s.AddressSpaceLimitBytes)
	parseBool("JVM_MAX_RAM_FROM_LIMIT", "jvm_max_ram_from_limit", &s.JVMMaxRAMFromLimit)
	parseFloat("SUPERVISOR_INTERVAL_SECONDS", "supervisor_interval_seconds", &s.SupervisorIntervalSeconds)
	parseInt64("DISK_LIMIT_BYTES", "disk_limit_bytes", &s.DiskLimitBytes)
	parseFloat("DISK_CHECK_INTERVAL_SECONDS", "disk_check_interval_seconds", &s.DiskCheckIntervalSeconds)
	parseInt64("IO_READ_BPS", "io_read_bps", &s.IOReadBPS)
	parseInt64("IO_WRITE_BPS", "io_write_bps", &s.IOWriteBPS)
	parseInt64("IO_READ_IOPS", "io_read_iops", &s.IOReadIOPS)
	parseInt64("IO_WRITE_IOPS", "io_write_iops", &s.IOWriteIOPS)
	str("IO_DEVICE", &s.IODevice)
	parseInt("MAX_OPEN_FILES", "max_open_files", &s.MaxOpenFiles)
	parseInt64("MAX_FILE_SIZE_BYTES", "max_file_size_bytes", &s.MaxFileSizeBytes)
	parseInt64("MAX_OUTPUT_BYTES", "max_output_bytes", &s.MaxOutputBytes)
	parseInt("MAX_PARALLEL_EXECS_PER_SANDBOX", "max_parallel_execs_per_sandbox", &s.MaxParallelExecsPerSandbox)
	str("TELEMETRY_SINK", &s.TelemetrySink)
	str("CREDENTIAL_BROKER", &s.CredentialBroker)
	parseInt64("MAX_FILE_API_BYTES", "max_file_api_bytes", &s.MaxFileAPIBytes)
	parseInt("MAX_LIST_ENTRIES", "max_list_entries", &s.MaxListEntries)
	parseInt("DEFAULT_TIMEOUT_SECONDS", "default_timeout_seconds", &s.DefaultTimeoutSeconds)
	parseFloat("TERMINATE_GRACE_SECONDS", "terminate_grace_seconds", &s.TerminateGraceSeconds)
	parseList("READONLY_MOUNTS", &s.ReadonlyMounts)
	parseList("HTTP_PROXIES", &s.HTTPProxies)
	str("NO_PROXY", &s.NoProxy)
	parseList("EGRESS_DENIED_ADDRESSES", &s.EgressDeniedAddresses)
	parseList("EGRESS_ALLOWED_LITERALS", &s.EgressAllowedLiterals)
	str("PYTHON_INDEX_URL", &s.PythonIndexURL)
	str("NPM_REGISTRY", &s.NPMRegistry)
	str("GO_PROXY", &s.GoProxy)
	str("GO_SUMDB", &s.GoSumDB)
	str("CARGO_REGISTRY_URL", &s.CargoRegistryURL)
	str("MAVEN_REPOSITORY_URL", &s.MavenRepositoryURL)
	str("JAVA_HOME", &s.JavaHome)
	str("RUST_LAUNCHER_DIR", &s.RustLauncherDir)
	parseList("TOOLCHAINS", &s.Toolchains)
	parseList("MCP_ALLOWED_HOSTS", &s.MCPAllowedHosts)
	str("BLOBSTORE_ENDPOINT", &s.BlobStoreEndpoint)
	str("BLOBSTORE_BUCKET", &s.BlobStoreBucket)
	str("BLOBSTORE_BASE_PREFIX", &s.BlobStoreBasePrefix)
	str("BLOBSTORE_REGION", &s.BlobStoreRegion)
	str("OBJECT_STORE_BACKEND", &s.ObjectStoreBackend)
	str("TEMPLATE_ROOT", &s.TemplateRoot)
	parseOptInt64("TEMPLATE_CACHE_MAX_BYTES", "template_cache_max_bytes", &s.TemplateCacheMaxBytes)
	parseInt64("TEMPLATE_MAX_EXTRACT_BYTES", "template_max_extract_bytes", &s.TemplateMaxExtractBytes)
	parseInt64("TEMPLATE_MAX_ARCHIVE_BYTES", "template_max_archive_bytes", &s.TemplateMaxArchiveBytes)
	parseInt("TEMPLATE_SNAPSHOT_MAX_ENTRIES", "template_snapshot_max_entries", &s.TemplateSnapshotMaxEntries)
	parseInt("TEMPLATE_SNAPSHOT_MAX_DEPTH", "template_snapshot_max_depth", &s.TemplateSnapshotMaxDepth)
	parseFloat("TEMPLATE_SNAPSHOT_TIMEOUT_SECONDS", "template_snapshot_timeout_seconds", &s.TemplateSnapshotTimeoutSec)

	if firstErr != nil {
		return nil, firstErr
	}
	if err := s.Validate(); err != nil {
		return nil, err
	}
	return s, nil
}

// Validate normalizes and validates every constrained setting field.
func (s *Settings) Validate() error {
	s.IsolationLevel = strings.ToLower(strings.TrimSpace(s.IsolationLevel))
	switch s.IsolationLevel {
	case "auto", "0", "landlock", "1", "basic", "2", "standard", "3", "strict":
	default:
		return &ValidationError{Field: "isolation_level", Type: "value_error", Msg: "invalid isolation level"}
	}

	var err error
	if s.IsolationRequiredFeatures, err = validateFeatureList("isolation_required_features", s.IsolationRequiredFeatures); err != nil {
		return err
	}
	if s.IsolationOptionalFeatures, err = validateFeatureList("isolation_optional_features", s.IsolationOptionalFeatures); err != nil {
		return err
	}

	s.NetworkMode = strings.ToLower(strings.TrimSpace(s.NetworkMode))
	if s.NetworkMode != "host" && s.NetworkMode != "isolated" {
		return &ValidationError{Field: "network_mode", Type: "value_error", Msg: "network_mode must be 'host' or 'isolated'"}
	}

	for _, pair := range []struct {
		field string
		val   *string
	}{
		{"execution_backend", &s.ExecutionBackend},
		{"metadata_backend", &s.MetadataBackend},
		{"registry_backend", &s.RegistryBackend},
		{"object_store_backend", &s.ObjectStoreBackend},
		{"credential_broker", &s.CredentialBroker},
	} {
		trimmed := strings.TrimSpace(*pair.val)
		if trimmed == "" {
			return &ValidationError{Field: pair.field, Type: "value_error", Msg: "must not be empty"}
		}
		if spi.IsExternalURI(trimmed) {
			*pair.val = trimmed
		} else {
			*pair.val = strings.ToLower(trimmed)
		}
	}

	s.CgroupMode = strings.ToLower(strings.TrimSpace(s.CgroupMode))
	if s.CgroupMode != "auto" && s.CgroupMode != "required" && s.CgroupMode != "off" {
		return &ValidationError{Field: "cgroup_mode", Type: "value_error", Msg: "must be auto, required, or off"}
	}
	s.SuspendSnapshot = strings.ToLower(strings.TrimSpace(s.SuspendSnapshot))
	if s.SuspendSnapshot != "auto" && s.SuspendSnapshot != "always" && s.SuspendSnapshot != "never" {
		return &ValidationError{Field: "suspend_snapshot", Type: "value_error", Msg: "must be auto, always, or never"}
	}

	if s.MaxParallelExecsPerSandbox < 1 || s.MaxParallelExecsPerSandbox > 64 {
		return &ValidationError{Field: "max_parallel_execs_per_sandbox", Type: "value_error", Msg: "must be between 1 and 64"}
	}
	if s.MaxListEntries < 1 || s.MaxListEntries > 10000 {
		return &ValidationError{Field: "max_list_entries", Type: "value_error", Msg: "must be between 1 and 10000"}
	}
	if s.SuspendedRetentionSeconds < 0 {
		return &ValidationError{Field: "suspended_retention_seconds", Type: "value_error", Msg: "must be >= 0"}
	}
	if s.OrphanDormantDirTTLSeconds < 0 {
		return &ValidationError{Field: "orphan_dormant_dir_ttl_seconds", Type: "value_error", Msg: "must be >= 0"}
	}
	if s.CPUQuota < 0 || s.MemoryLimitBytes < 0 || s.PIDsLimit < 0 || s.WorkerMemoryReserveBytes < 0 || s.AddressSpaceLimitBytes < 0 || s.DiskLimitBytes < 0 || s.IOReadBPS < 0 || s.IOWriteBPS < 0 || s.IOReadIOPS < 0 || s.IOWriteIOPS < 0 {
		return &ValidationError{Field: "resource_limits", Type: "value_error", Msg: "resource limits must be >= 0"}
	}
	if s.SupervisorIntervalSeconds <= 0 || s.SupervisorIntervalSeconds > 5.0 || math.IsNaN(s.SupervisorIntervalSeconds) {
		return &ValidationError{Field: "supervisor_interval_seconds", Type: "value_error", Msg: "must be in (0, 5]"}
	}
	if s.DiskCheckIntervalSeconds <= 0 || math.IsNaN(s.DiskCheckIntervalSeconds) {
		return &ValidationError{Field: "disk_check_interval_seconds", Type: "value_error", Msg: "must be > 0"}
	}
	if s.TemplateSnapshotMaxEntries < 1 {
		return &ValidationError{Field: "template_snapshot_max_entries", Type: "value_error", Msg: "must be >= 1"}
	}
	if s.TemplateSnapshotMaxDepth < 1 || s.TemplateSnapshotMaxDepth > 256 {
		return &ValidationError{Field: "template_snapshot_max_depth", Type: "value_error", Msg: "must be in [1, 256]"}
	}
	if math.IsNaN(s.TemplateSnapshotTimeoutSec) || math.IsInf(s.TemplateSnapshotTimeoutSec, 0) || s.TemplateSnapshotTimeoutSec <= 0 {
		return &ValidationError{Field: "template_snapshot_timeout_seconds", Type: "value_error", Msg: "must be positive and finite"}
	}

	// Validate toolchains: lower, dedup preserving order, non-empty, known.
	seen := make(map[string]struct{}, len(s.Toolchains))
	normalizedTC := make([]string, 0, len(s.Toolchains))
	for _, raw := range s.Toolchains {
		name := strings.ToLower(strings.TrimSpace(raw))
		if name == "" {
			continue
		}
		if _, ok := supportedToolchains[name]; !ok {
			return &ValidationError{Field: "toolchains", Type: "value_error", Msg: "unsupported toolchain: " + name}
		}
		if _, dup := seen[name]; !dup {
			seen[name] = struct{}{}
			normalizedTC = append(normalizedTC, name)
		}
	}
	if len(normalizedTC) == 0 {
		return &ValidationError{Field: "toolchains", Type: "value_error", Msg: "at least one toolchain must be configured"}
	}
	s.Toolchains = normalizedTC

	for _, entry := range s.EgressDeniedAddresses {
		if strings.Contains(entry, "/") {
			if _, err := netip.ParsePrefix(entry); err != nil {
				return &ValidationError{Field: "egress_denied_addresses", Type: "value_error", Msg: "invalid CIDR"}
			}
		} else if _, err := netip.ParseAddr(entry); err != nil {
			return &ValidationError{Field: "egress_denied_addresses", Type: "value_error", Msg: "invalid IP address"}
		}
	}
	for _, entry := range s.EgressAllowedLiterals {
		if _, err := netip.ParseAddr(entry); err != nil {
			return &ValidationError{Field: "egress_allowed_literals", Type: "value_error", Msg: "invalid IP address"}
		}
	}

	return nil
}

func validateFeatureList(field string, items []string) ([]string, error) {
	seen := make(map[string]struct{}, len(items))
	out := make([]string, 0, len(items))
	for _, raw := range items {
		f := strings.ToLower(strings.TrimSpace(raw))
		if f == "" {
			continue
		}
		if _, ok := supportedFeatures[f]; !ok {
			return nil, &ValidationError{Field: field, Type: "value_error", Msg: "unsupported isolation feature: " + f}
		}
		if _, dup := seen[f]; !dup {
			seen[f] = struct{}{}
			out = append(out, f)
		}
	}
	sort.Strings(out)
	return out, nil
}

// WorkspaceRoot returns SharedRoot if set, else LocalRoot.
func (s *Settings) WorkspaceRoot() string {
	if s.SharedRoot != "" {
		return s.SharedRoot
	}
	return s.LocalRoot
}

// TemplateCacheRoot returns TemplateRoot if set, else <workspace_root>/../templates.
func (s *Settings) TemplateCacheRoot() string {
	if s.TemplateRoot != "" {
		return s.TemplateRoot
	}
	return filepath.Join(filepath.Dir(s.WorkspaceRoot()), "templates")
}

// WorkerEndpoint returns scheme://advertise_host:port.
func (s *Settings) WorkerEndpoint() string {
	return fmt.Sprintf("%s://%s:%d", s.AdvertiseScheme, s.AdvertiseHost, s.Port)
}

// ResolvedDatabaseURL returns DatabaseURL or the default local SQLite URL.
func (s *Settings) ResolvedDatabaseURL() string {
	if strings.TrimSpace(s.DatabaseURL) != "" {
		return s.DatabaseURL
	}
	return "sqlite+aiosqlite:///./data/agent-sandbox.db"
}

// StorageMode returns "shared" when SharedRoot is set, else "local".
func (s *Settings) StorageMode() string {
	if s.SharedRoot != "" {
		return "shared"
	}
	return "local"
}

// GetEnvironment reads SANDBOX_ENVIRONMENT (default "local").
func GetEnvironment() (string, error) {
	env := strings.ToLower(strings.TrimSpace(os.Getenv("SANDBOX_ENVIRONMENT")))
	if env == "" {
		return "local", nil
	}
	if _, ok := validEnvironments[env]; !ok {
		return "", fmt.Errorf("invalid SANDBOX_ENVIRONMENT: %q", env)
	}
	return env, nil
}

// GetEnvironmentType returns "<ENV>[-<ZONE>][-<REGION>]".
func GetEnvironmentType() string {
	env, err := GetEnvironment()
	if err != nil {
		env = "local"
	}
	parts := []string{strings.ToUpper(env)}
	if zone := strings.TrimSpace(os.Getenv("SANDBOX_ZONE")); zone != "" {
		parts = append(parts, zone)
	}
	if region := strings.TrimSpace(os.Getenv("SANDBOX_REGION")); region != "" {
		parts = append(parts, region)
	}
	return strings.Join(parts, "-")
}

// NormalizePrefix strips whitespace and slashes, appending a single "/" when non-empty.
func NormalizePrefix(prefix string) string {
	trimmed := strings.Trim(strings.TrimSpace(prefix), "/")
	if trimmed == "" {
		return ""
	}
	return trimmed + "/"
}

// SplitStringList parses either a JSON array or a comma-separated string.
func SplitStringList(raw string) []string {
	text := strings.TrimSpace(raw)
	if text == "" {
		return []string{}
	}
	if strings.HasPrefix(text, "[") {
		var parsed []any
		if err := json.Unmarshal([]byte(text), &parsed); err == nil {
			out := make([]string, 0, len(parsed))
			for _, item := range parsed {
				s := strings.TrimSpace(fmt.Sprint(item))
				if s != "" {
					out = append(out, s)
				}
			}
			return out
		}
	}
	parts := strings.Split(text, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func envDefault(key, fallback string) string {
	if v, ok := os.LookupEnv(key); ok {
		return v
	}
	return fallback
}

func parseBoolValue(v string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "t", "yes", "y", "on":
		return true, true
	case "0", "false", "f", "no", "n", "off":
		return false, true
	default:
		return false, false
	}
}

func loadDotEnv(path string) map[string]string {
	out := map[string]string{}
	f, err := os.Open(path)
	if err != nil {
		return out
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
			v = v[1 : len(v)-1]
		}
		if k != "" {
			out[k] = v
		}
	}
	return out
}

// ToSPIConfig builds a sanitized configuration view for Go and cross-language SPI plugins.
// Deliberately omits secrets like InternalToken and database passwords.
func (s *Settings) ToSPIConfig() spi.Config {
	return spi.Config{
		Raw: map[string]any{
			"host":                  s.Host,
			"port":                  s.Port,
			"advertise_host":        s.AdvertiseHost,
			"worker_endpoint":       s.WorkerEndpoint(),
			"profile_id":            s.ProfileID,
			"profile_hash":          s.ProfileHash,
			"isolation_level":       s.IsolationLevel,
			"network_mode":          s.NetworkMode,
			"workspace_root":        s.WorkspaceRoot(),
			"storage_mode":          s.StorageMode(),
			"workspace_backend":     s.WorkspaceBackend,
			"execution_backend":     s.ExecutionBackend,
			"metadata_backend":      s.MetadataBackend,
			"registry_backend":      s.RegistryBackend,
			"object_store_backend":  s.ObjectStoreBackend,
			"credential_broker":     s.CredentialBroker,
			"telemetry_sink":        s.TelemetrySink,
			"worker_capacity":       s.WorkerCapacity,
			"uid_start":             s.UIDStart,
			"uid_end":               s.UIDEnd,
			"blobstore_endpoint":    s.BlobStoreEndpoint,
			"blobstore_bucket":      s.BlobStoreBucket,
			"blobstore_base_prefix": s.BlobStoreBasePrefix,
			"blobstore_region":      s.BlobStoreRegion,
			"heartbeat_ttl_seconds": s.HeartbeatTTLSeconds,
			"idle_ttl_seconds":      s.IdleTTLSeconds,
		},
	}
}

