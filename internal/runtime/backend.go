package runtime

import (
	"context"
	"errors"

	"github.com/fliaping/sandloom/internal/blobstore"
	"github.com/fliaping/sandloom/internal/config"
	"github.com/fliaping/sandloom/internal/templates"
	"github.com/fliaping/sandloom/internal/workspace"
	"github.com/fliaping/sandloom/pkg/spi"
)

// Runtime is the full worker runtime contract consumed by SandboxService and httpapi.
// Implemented by both the built-in *SandboxRuntime and ExternalRuntimeAdapter (for
// custom Go or cross-language spi.ExecutionBackend plugins).
type Runtime interface {
	spi.ExecutionBackend

	// Optional workspace/lifecycle extensions (no-op or unsupported on minimal plugins).
	AttachTemplates(ctx context.Context, sandboxID string, records []templates.Record) ([]map[string]any, error)
	BuildTemplate(ctx context.Context, sb *LocalSandbox, name, sourcePath, description string, labels map[string]string) (templates.Record, error)
	PruneTemplateCache() [][2]string
	CleanupTrash()
	LocalWorkspaceIDs() []string
	ReclaimOrphanWorkspaces(orphaned []string, ttlSeconds int) []string
	AdoptDormant(sandboxID string, generation int64, uid int, suspendedAt float64, snapshot bool) bool
	ReclaimDormantDisk() []string
	DeleteSharedLayerfsProject(sandboxID string, uid int)
	LayerfsInfo() map[string]any
}

// LayerfsInfo returns LayerFS diagnostic metadata for /healthz, or nil if directory backend.
func (r *SandboxRuntime) LayerfsInfo() map[string]any {
	if r.Layerfs == nil {
		return nil
	}
	return r.Layerfs.Describe()
}

// NewBackend creates the built-in Bubblewrap/Landlock runtime or loads a Go /
// cross-language ExecutionBackend SPI plugin.
func NewBackend(settings *config.Settings, store blobstore.ObjectStore) (Runtime, error) {
	if settings.ExecutionBackend == "" || settings.ExecutionBackend == "bubblewrap" {
		return New(settings, store)
	}
	ext, err := spi.CreateExecutionBackend(settings.ExecutionBackend, settings.ToSPIConfig())
	if err != nil {
		return nil, err
	}
	return &ExternalRuntimeAdapter{ExecutionBackend: ext}, nil
}

// ExternalRuntimeAdapter adapts any spi.ExecutionBackend plugin to the full Runtime contract.
type ExternalRuntimeAdapter struct {
	spi.ExecutionBackend
}

func (a *ExternalRuntimeAdapter) AttachTemplates(context.Context, string, []templates.Record) ([]map[string]any, error) {
	return nil, errors.New("SANDBOX_TEMPLATES_UNSUPPORTED")
}

func (a *ExternalRuntimeAdapter) BuildTemplate(context.Context, *LocalSandbox, string, string, string, map[string]string) (templates.Record, error) {
	return templates.Record{}, errors.New("SANDBOX_TEMPLATES_UNSUPPORTED")
}

func (a *ExternalRuntimeAdapter) PruneTemplateCache() [][2]string             { return nil }
func (a *ExternalRuntimeAdapter) CleanupTrash()                               {}
func (a *ExternalRuntimeAdapter) LocalWorkspaceIDs() []string                 { return nil }
func (a *ExternalRuntimeAdapter) ReclaimOrphanWorkspaces([]string, int) []string { return nil }
func (a *ExternalRuntimeAdapter) AdoptDormant(string, int64, int, float64, bool) bool { return false }
func (a *ExternalRuntimeAdapter) ReclaimDormantDisk() []string                { return nil }
func (a *ExternalRuntimeAdapter) DeleteSharedLayerfsProject(string, int)      {}
func (a *ExternalRuntimeAdapter) LayerfsInfo() map[string]any                 { return nil }

// Compile-time interface assertions.
var (
	_ Runtime                  = (*SandboxRuntime)(nil)
	_ Runtime                  = (*ExternalRuntimeAdapter)(nil)
	_ func() []workspace.Entry = nil
)
