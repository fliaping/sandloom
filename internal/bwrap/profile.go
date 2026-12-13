package bwrap

import (
	"fmt"
	"sort"
	"strings"
)

// Profile configures Bubblewrap isolation, rlimits, and read-only system mounts.
type Profile struct {
	ProfileID            string
	ProfileHash          string
	BubblewrapPath       string
	SetprivPath          string
	PrlimitPath          string
	MinimumVersion       string
	IsolationLevel       IsolationLevel
	AdditionalFeatures   []string
	NetworkIsolated      bool
	DisableNestedUserns  bool
	RootDropUID          int
	TmpfsBytes           int64
	CPUSeconds           *int
	MaxProcesses         *int
	MaxOpenFiles         int
	MaxFileSizeBytes     int64
	MaxAddressSpaceBytes *int64
	ReadonlyMounts       []string
}

func (p *Profile) Validate() error {
	for _, f := range p.AdditionalFeatures {
		if _, ok := supportedAdditional[f]; !ok {
			return fmt.Errorf("unsupported additional feature: %q", f)
		}
	}
	if strings.TrimSpace(p.ProfileID) == "" || strings.TrimSpace(p.ProfileHash) == "" {
		return fmt.Errorf("profile_id and profile_hash must be non-empty")
	}
	if p.RootDropUID < 1 {
		return fmt.Errorf("root_drop_uid must be >= 1")
	}
	if p.TmpfsBytes < 1 || p.MaxOpenFiles < 1 || p.MaxFileSizeBytes < 1 {
		return fmt.Errorf("tmpfs_bytes, max_open_files, max_file_size_bytes must be >= 1")
	}
	if p.CPUSeconds != nil && *p.CPUSeconds < 1 {
		return fmt.Errorf("cpu_seconds must be >= 1")
	}
	if p.MaxProcesses != nil && *p.MaxProcesses < 1 {
		return fmt.Errorf("max_processes must be >= 1")
	}
	if p.MaxAddressSpaceBytes != nil && *p.MaxAddressSpaceBytes < 1 {
		return fmt.Errorf("max_address_space_bytes must be >= 1")
	}
	return nil
}

// Features returns sorted deduplicated active features (pid_namespace implies private_procfs).
func (p *Profile) Features() []string {
	set := make(map[string]struct{})
	for _, f := range p.IsolationLevel.Features() {
		set[f] = struct{}{}
	}
	for _, f := range p.AdditionalFeatures {
		set[f] = struct{}{}
	}
	if _, ok := set["pid_namespace"]; ok {
		set["private_procfs"] = struct{}{}
	}
	return sortedKeys(set)
}

func (p *Profile) HasFeature(name string) bool {
	for _, f := range p.Features() {
		if f == name {
			return true
		}
	}
	return false
}

// EffectiveProfileHash matches Python SandboxRuntimeProfile.effective_profile_hash exactly.
func (p *Profile) EffectiveProfileHash() string {
	network := "net-host"
	if p.NetworkIsolated {
		network = "net-none"
	}
	suffix := fmt.Sprintf("-%s-%s", p.IsolationLevel.Label(), network)
	baseSet := make(map[string]struct{})
	for _, f := range p.IsolationLevel.Features() {
		baseSet[f] = struct{}{}
	}
	extraSet := make(map[string]struct{})
	for _, f := range p.AdditionalFeatures {
		if _, inBase := baseSet[f]; !inBase {
			extraSet[f] = struct{}{}
		}
	}
	if len(extraSet) > 0 {
		extras := sortedKeys(extraSet)
		sort.Strings(extras)
		suffix += "-with-" + strings.Join(extras, "-")
	}
	if !p.DisableNestedUserns {
		suffix += "-nested-userns"
	}
	if strings.HasSuffix(p.ProfileHash, suffix) {
		return p.ProfileHash
	}
	return p.ProfileHash + suffix
}
