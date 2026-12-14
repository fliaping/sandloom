package spi

import (
	"fmt"
	"strings"
	"sync"
)

// Factory signatures for Go compile-time SPI registration.
type (
	MetadataStoreFactory    func(cfg Config) (MetadataStore, error)
	RegistryFactory         func(cfg Config) (Registry, error)
	ObjectStoreFactory      func(cfg Config) (ObjectStore, error)
	ExecutionBackendFactory func(cfg Config) (ExecutionBackend, error)
	TelemetrySinkFactory    func(cfg Config) (TelemetrySink, error)
	CredentialBrokerFactory func(cfg Config) (CredentialBroker, error)
)

// ExternalResolver builds a cross-language external plugin adapter for URIs
// matching unix://, http://, https://, or exec:. Registered automatically by
// package pkg/spi/extplugin.
type ExternalResolver struct {
	MetadataStore    MetadataStoreFactory
	Registry         RegistryFactory
	ObjectStore      ObjectStoreFactory
	ExecutionBackend ExecutionBackendFactory
	TelemetrySink    TelemetrySinkFactory
	CredentialBroker CredentialBrokerFactory
}

var (
	regMu sync.RWMutex

	metadataStores    = map[string]MetadataStoreFactory{}
	registries        = map[string]RegistryFactory{}
	objectStores      = map[string]ObjectStoreFactory{}
	executionBackends = map[string]ExecutionBackendFactory{}
	telemetrySinks    = map[string]TelemetrySinkFactory{}
	credentialBrokers = map[string]CredentialBrokerFactory{}

	externalResolver ExternalResolver
)

// IsExternalURI reports whether selector points to a cross-language external plugin.
func IsExternalURI(selector string) bool {
	s := strings.TrimSpace(selector)
	lower := strings.ToLower(s)
	return strings.HasPrefix(lower, "unix://") ||
		strings.HasPrefix(lower, "http://") ||
		strings.HasPrefix(lower, "https://") ||
		strings.HasPrefix(lower, "exec:")
}

// SetExternalResolver wires the cross-language transport resolver (called by extplugin.init).
func SetExternalResolver(r ExternalResolver) {
	regMu.Lock()
	externalResolver = r
	regMu.Unlock()
}

func normalizeName(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

func pluginErr(group, name, detail string) error {
	return fmt.Errorf("plugin %q in '%s' is %s", name, group, detail)
}

// RegisterMetadataStore registers a Go compile-time MetadataStore plugin.
func RegisterMetadataStore(name string, f MetadataStoreFactory) {
	key := normalizeName(name)
	if key == "" || f == nil {
		panic("spi: invalid MetadataStore registration")
	}
	regMu.Lock()
	metadataStores[key] = f
	regMu.Unlock()
}

// RegisterRegistry registers a Go compile-time Registry plugin.
func RegisterRegistry(name string, f RegistryFactory) {
	key := normalizeName(name)
	if key == "" || f == nil {
		panic("spi: invalid Registry registration")
	}
	regMu.Lock()
	registries[key] = f
	regMu.Unlock()
}

// RegisterObjectStore registers a Go compile-time ObjectStore plugin.
func RegisterObjectStore(name string, f ObjectStoreFactory) {
	key := normalizeName(name)
	if key == "" || f == nil {
		panic("spi: invalid ObjectStore registration")
	}
	regMu.Lock()
	objectStores[key] = f
	regMu.Unlock()
}

// RegisterExecutionBackend registers a Go compile-time ExecutionBackend plugin.
func RegisterExecutionBackend(name string, f ExecutionBackendFactory) {
	key := normalizeName(name)
	if key == "" || f == nil {
		panic("spi: invalid ExecutionBackend registration")
	}
	regMu.Lock()
	executionBackends[key] = f
	regMu.Unlock()
}

// RegisterTelemetrySink registers a Go compile-time TelemetrySink plugin.
func RegisterTelemetrySink(name string, f TelemetrySinkFactory) {
	key := normalizeName(name)
	if key == "" || f == nil {
		panic("spi: invalid TelemetrySink registration")
	}
	regMu.Lock()
	telemetrySinks[key] = f
	regMu.Unlock()
}

// RegisterCredentialBroker registers a Go compile-time CredentialBroker plugin.
func RegisterCredentialBroker(name string, f CredentialBrokerFactory) {
	key := normalizeName(name)
	if key == "" || f == nil {
		panic("spi: invalid CredentialBroker registration")
	}
	regMu.Lock()
	credentialBrokers[key] = f
	regMu.Unlock()
}

// CreateMetadataStore resolves a registered Go plugin or cross-language external plugin.
// Fails closed if unknown.
func CreateMetadataStore(name string, cfg Config) (MetadataStore, error) {
	raw := strings.TrimSpace(name)
	cfg.PluginName = raw
	if IsExternalURI(raw) {
		regMu.RLock()
		fn := externalResolver.MetadataStore
		regMu.RUnlock()
		if fn == nil {
			return nil, pluginErr(GroupMetadataStores, raw, "unsupported (external plugin bridge not linked)")
		}
		cfg.Endpoint = raw
		return fn(cfg)
	}
	key := normalizeName(raw)
	regMu.RLock()
	fn := metadataStores[key]
	regMu.RUnlock()
	if fn == nil {
		return nil, pluginErr(GroupMetadataStores, key, "not installed")
	}
	return fn(cfg)
}

// CreateRegistry resolves a registered Go plugin or cross-language external plugin.
func CreateRegistry(name string, cfg Config) (Registry, error) {
	raw := strings.TrimSpace(name)
	cfg.PluginName = raw
	if IsExternalURI(raw) {
		regMu.RLock()
		fn := externalResolver.Registry
		regMu.RUnlock()
		if fn == nil {
			return nil, pluginErr(GroupRegistries, raw, "unsupported (external plugin bridge not linked)")
		}
		cfg.Endpoint = raw
		return fn(cfg)
	}
	key := normalizeName(raw)
	regMu.RLock()
	fn := registries[key]
	regMu.RUnlock()
	if fn == nil {
		return nil, pluginErr(GroupRegistries, key, "not installed")
	}
	return fn(cfg)
}

// CreateObjectStore resolves a registered Go plugin or cross-language external plugin.
func CreateObjectStore(name string, cfg Config) (ObjectStore, error) {
	raw := strings.TrimSpace(name)
	cfg.PluginName = raw
	if IsExternalURI(raw) {
		regMu.RLock()
		fn := externalResolver.ObjectStore
		regMu.RUnlock()
		if fn == nil {
			return nil, pluginErr(GroupObjectStores, raw, "unsupported (external plugin bridge not linked)")
		}
		cfg.Endpoint = raw
		return fn(cfg)
	}
	key := normalizeName(raw)
	regMu.RLock()
	fn := objectStores[key]
	regMu.RUnlock()
	if fn == nil {
		return nil, pluginErr(GroupObjectStores, key, "not installed")
	}
	return fn(cfg)
}

// CreateExecutionBackend resolves a registered Go plugin or cross-language external plugin.
func CreateExecutionBackend(name string, cfg Config) (ExecutionBackend, error) {
	raw := strings.TrimSpace(name)
	cfg.PluginName = raw
	if IsExternalURI(raw) {
		regMu.RLock()
		fn := externalResolver.ExecutionBackend
		regMu.RUnlock()
		if fn == nil {
			return nil, pluginErr(GroupExecutionBackends, raw, "unsupported (external plugin bridge not linked)")
		}
		cfg.Endpoint = raw
		return fn(cfg)
	}
	key := normalizeName(raw)
	regMu.RLock()
	fn := executionBackends[key]
	regMu.RUnlock()
	if fn == nil {
		return nil, pluginErr(GroupExecutionBackends, key, "not installed")
	}
	return fn(cfg)
}

// CreateTelemetrySink resolves a registered Go plugin or cross-language external plugin.
func CreateTelemetrySink(name string, cfg Config) (TelemetrySink, error) {
	raw := strings.TrimSpace(name)
	cfg.PluginName = raw
	if IsExternalURI(raw) {
		regMu.RLock()
		fn := externalResolver.TelemetrySink
		regMu.RUnlock()
		if fn == nil {
			return nil, pluginErr(GroupTelemetrySinks, raw, "unsupported (external plugin bridge not linked)")
		}
		cfg.Endpoint = raw
		return fn(cfg)
	}
	key := normalizeName(raw)
	regMu.RLock()
	fn := telemetrySinks[key]
	regMu.RUnlock()
	if fn == nil {
		return nil, pluginErr(GroupTelemetrySinks, key, "not installed")
	}
	return fn(cfg)
}

// CreateCredentialBroker resolves a registered Go plugin or cross-language external plugin.
func CreateCredentialBroker(name string, cfg Config) (CredentialBroker, error) {
	raw := strings.TrimSpace(name)
	cfg.PluginName = raw
	if IsExternalURI(raw) {
		regMu.RLock()
		fn := externalResolver.CredentialBroker
		regMu.RUnlock()
		if fn == nil {
			return nil, pluginErr(GroupCredentialBrokers, raw, "unsupported (external plugin bridge not linked)")
		}
		cfg.Endpoint = raw
		return fn(cfg)
	}
	key := normalizeName(raw)
	regMu.RLock()
	fn := credentialBrokers[key]
	regMu.RUnlock()
	if fn == nil {
		return nil, pluginErr(GroupCredentialBrokers, key, "not installed")
	}
	return fn(cfg)
}
