package bwrap

import (
	"fmt"
	"sort"
	"strings"
)

// IsolationLevel is a monotonic sandbox isolation tier.
type IsolationLevel int

const (
	IsolationLandlock IsolationLevel = 0
	IsolationBasic    IsolationLevel = 1
	IsolationStandard IsolationLevel = 2
	IsolationStrict   IsolationLevel = 3
)

func (l IsolationLevel) Label() string {
	switch l {
	case IsolationLandlock:
		return "landlock"
	case IsolationBasic:
		return "basic"
	case IsolationStandard:
		return "standard"
	case IsolationStrict:
		return "strict"
	default:
		return fmt.Sprintf("unknown(%d)", int(l))
	}
}

func (l IsolationLevel) Features() []string {
	if l == IsolationLandlock {
		return []string{
			"resource_limits",
			"no_new_privileges",
			"uid_separation",
			"landlock_fs",
			"private_tmp",
			"readonly_system_mounts",
		}
	}
	basic := []string{
		"resource_limits",
		"no_new_privileges",
		"uid_separation",
		"user_namespace",
		"mount_namespace",
		"ipc_namespace",
		"uts_namespace",
		"private_tmp",
		"readonly_system_mounts",
	}
	switch l {
	case IsolationBasic:
		return basic
	case IsolationStandard:
		return append(basic, "pid_namespace", "private_procfs")
	case IsolationStrict:
		return append(basic, "pid_namespace", "private_procfs", "cgroup_namespace")
	default:
		return nil
	}
}

func ParseIsolationLevel(raw string) (IsolationLevel, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "0", "landlock":
		return IsolationLandlock, nil
	case "1", "basic":
		return IsolationBasic, nil
	case "2", "standard":
		return IsolationStandard, nil
	case "3", "strict":
		return IsolationStrict, nil
	default:
		return 0, fmt.Errorf("unknown isolation level: %q", raw)
	}
}

// IsolationSelection captures negotiated isolation evidence.
type IsolationSelection struct {
	Requested string
	Selected  IsolationLevel
	Supported []IsolationLevel
	Failures  map[string]string
}

func (s IsolationSelection) MaxSupported() IsolationLevel {
	return s.Supported[len(s.Supported)-1]
}

func (s IsolationSelection) AsMap() map[string]any {
	sup := make([]string, len(s.Supported))
	for i, lvl := range s.Supported {
		sup[i] = lvl.Label()
	}
	failures := s.Failures
	if failures == nil {
		failures = map[string]string{}
	}
	return map[string]any{
		"requested_level":     s.Requested,
		"selected_level":      s.Selected.Label(),
		"max_supported_level": s.MaxSupported().Label(),
		"supported_levels":    sup,
		"features":            s.Selected.Features(),
		"probe_failures":      failures,
	}
}

// NegotiateIsolation probes from STRICT down to BASIC without short-circuiting.
func NegotiateIsolation(requested string, probe func(IsolationLevel) (bool, string)) (IsolationSelection, error) {
	ordered := []IsolationLevel{IsolationStrict, IsolationStandard, IsolationBasic}
	results := make(map[IsolationLevel]bool, 3)
	failures := make(map[string]string)
	for _, lvl := range ordered {
		ok, detail := probe(lvl)
		results[lvl] = ok
		if !ok {
			failures[lvl.Label()] = detail
		}
	}
	supported := make([]IsolationLevel, 0, 3)
	for _, lvl := range []IsolationLevel{IsolationBasic, IsolationStandard, IsolationStrict} {
		if results[lvl] {
			supported = append(supported, lvl)
		}
	}
	if len(supported) == 0 {
		parts := make([]string, 0, len(failures))
		for k, v := range failures {
			parts = append(parts, k+"="+v)
		}
		sort.Strings(parts)
		return IsolationSelection{}, fmt.Errorf("no supported Bubblewrap isolation level: %s", strings.Join(parts, "; "))
	}
	normalized := strings.ToLower(strings.TrimSpace(requested))
	var selected IsolationLevel
	if normalized == "auto" {
		selected = supported[len(supported)-1]
	} else {
		var err error
		selected, err = ParseIsolationLevel(normalized)
		if err != nil {
			return IsolationSelection{}, err
		}
		if !results[selected] {
			detail := failures[selected.Label()]
			if detail == "" {
				detail = "capability probe failed"
			}
			return IsolationSelection{}, fmt.Errorf("requested isolation level %q is unavailable: %s", selected.Label(), detail)
		}
	}
	return IsolationSelection{
		Requested: normalized,
		Selected:  selected,
		Supported: supported,
		Failures:  failures,
	}, nil
}

// FeatureSelection holds additive negotiated isolation features.
type FeatureSelection struct {
	Enabled []string
	Skipped map[string]string
}

var supportedAdditional = map[string]struct{}{
	"pid_namespace":    {},
	"cgroup_namespace": {},
}

// NegotiateFeatures probes required additive features together, then each optional feature.
func NegotiateFeatures(
	baseline, required, optional []string,
	probe func([]string) (bool, string),
) (FeatureSelection, error) {
	base := make(map[string]struct{}, len(baseline))
	for _, f := range baseline {
		base[f] = struct{}{}
	}
	req := make(map[string]struct{}, len(required))
	for _, f := range required {
		if _, ok := supportedAdditional[f]; !ok {
			return FeatureSelection{}, fmt.Errorf("unsupported isolation features: [%s]", f)
		}
		req[f] = struct{}{}
	}
	opt := make(map[string]struct{}, len(optional))
	for _, f := range optional {
		if _, ok := supportedAdditional[f]; !ok {
			return FeatureSelection{}, fmt.Errorf("unsupported isolation features: [%s]", f)
		}
		opt[f] = struct{}{}
	}

	enabled := make(map[string]struct{})
	for f := range req {
		if _, inBase := base[f]; !inBase {
			enabled[f] = struct{}{}
		}
	}
	if len(enabled) > 0 {
		list := sortedKeys(enabled)
		if ok, detail := probe(list); !ok {
			return FeatureSelection{}, fmt.Errorf("required isolation features %v unavailable: %s", list, detail)
		}
	}

	skipped := make(map[string]string)
	candidates := make([]string, 0, len(opt))
	for f := range opt {
		if _, inReq := req[f]; inReq {
			continue
		}
		if _, inBase := base[f]; inBase {
			continue
		}
		candidates = append(candidates, f)
	}
	sort.Strings(candidates)
	for _, f := range candidates {
		proposed := make(map[string]struct{}, len(enabled)+1)
		for k := range enabled {
			proposed[k] = struct{}{}
		}
		proposed[f] = struct{}{}
		if ok, detail := probe(sortedKeys(proposed)); ok {
			enabled[f] = struct{}{}
		} else {
			skipped[f] = detail
		}
	}
	return FeatureSelection{
		Enabled: sortedKeys(enabled),
		Skipped: skipped,
	}, nil
}

func sortedKeys(m map[string]struct{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
