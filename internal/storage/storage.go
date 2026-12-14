package storage

import (
	"github.com/fliaping/sandloom/internal/config"
	"github.com/fliaping/sandloom/pkg/spi"
)

// MetadataStore defines the authoritative route, worker, exec, dormant, and fleet queries.
type MetadataStore = spi.MetadataStore

// New creates the built-in SQLStore or loads a registered Go / cross-language SPI MetadataStore.
func New(settings *config.Settings) (MetadataStore, error) {
	switch settings.MetadataBackend {
	case "auto", "sqlalchemy", "sql":
		return NewSQLStore(settings)
	default:
		return spi.CreateMetadataStore(settings.MetadataBackend, settings.ToSPIConfig())
	}
}
