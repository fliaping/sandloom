# Sandloom Hybrid SPI & Cross-Language Plugin Guide

Sandloom supports **two complementary extension models** across all 6 pluggable backend boundaries:

| Extension Point | Environment Variable | Go SPI Group |
|---|---|---|
| Metadata Store | `SANDBOX_METADATA_BACKEND` | `agent_sandbox.metadata_stores` |
| Worker Registry | `SANDBOX_REGISTRY_BACKEND` | `agent_sandbox.registries` |
| Object Store | `SANDBOX_OBJECT_STORE_BACKEND` | `agent_sandbox.object_stores` |
| Execution Backend | `SANDBOX_EXECUTION_BACKEND` | `agent_sandbox.execution_backends` |
| Telemetry Sink | `SANDBOX_TELEMETRY_SINK` | `agent_sandbox.telemetry_sinks` |
| Credential Broker | `SANDBOX_CREDENTIAL_BROKER` | `agent_sandbox.credential_brokers` |

All selections **fail closed**: an unknown or misconfigured backend name stops startup rather than silently falling back to a default backend.

---

## 1. Go Compile-Time SPI (`pkg/spi`, Zero Overhead)

For latency-critical backends or single-binary corporate builds, implement an interface from `github.com/fliaping/sandloom/pkg/spi` and register it in `init()`:

```go
package corpbroker

import (
    "context"
    "github.com/fliaping/sandloom/pkg/spi"
)

func init() {
    spi.RegisterCredentialBroker("corp-vault", func(cfg spi.Config) (spi.CredentialBroker, error) {
        return &VaultBroker{}, nil
    })
}

type VaultBroker struct{}

func (b *VaultBroker) ResolveEnv(ctx context.Context, sandboxID string, gen int64, sensitive map[string]string) (map[string]string, error) {
    // Resolve references from your Vault / KMS.
    return sensitive, nil
}

func (b *VaultBroker) Close() error { return nil }
```

Import `_ "corp.example/sandloom-plugins/corpbroker"` in your private `main` wrapper, compile once, and set `SANDBOX_CREDENTIAL_BROKER=corp-vault`.

---

## 2. Cross-Language External Plugins (Any Language)

Any language (Python, Rust, Java, Node.js, C++, Go) can implement any of the 6 SPIs without writing Go, using one of two built-in transports:

### Transport A: Unix Domain Socket / HTTP (Recommended for Containers & K8s Sidecars)

Configure any backend variable with a `unix://` or `http(s)://` URI:

```bash
SANDBOX_CREDENTIAL_BROKER=unix:///run/sandloom/vault.sock
SANDBOX_OBJECT_STORE_BACKEND=unix:///run/sandloom/corp-oss.sock
SANDBOX_TELEMETRY_SINK=http://127.0.0.1:9105
```

Sandloom sends keep-alive `POST /spi/v1/call` requests with JSON body:

```json
{"api_version": 1, "method": "ResolveEnv", "params": {"sandbox_id": "sbx-1", "generation": 1, "sensitive_env": {"TOKEN": "vault://app/tok"}}}
```

Your plugin answers `200 OK` with:

```json
{"ok": true, "result": {"env": {"TOKEN": "short-lived-secret"}}}
```

Or on error:

```json
{"ok": false, "error": "NotFound", "message": "object key not found"}
```

### Transport B: Persistent Stdio Child Process (`exec:`)

Zero socket setup — Sandloom launches one persistent child process and exchanges newline-delimited JSON using the exact same `RPCRequest` / `RPCResponse` envelope:

```bash
SANDBOX_CREDENTIAL_BROKER="exec:python3 /opt/plugins/python_uds_plugin.py --stdio"
```

Sanitized non-secret Sandloom settings are passed via `SANDBOX_PLUGIN_CONFIG` (JSON).

See [examples/plugins/python_uds_plugin.py](../examples/plugins/python_uds_plugin.py) for a complete zero-dependency Python reference plugin.
