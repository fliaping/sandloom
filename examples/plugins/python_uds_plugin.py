#!/usr/bin/env python3
"""Minimal cross-language Sandloom SPI plugin example (zero third-party deps).

Demonstrates both transports supported by Sandloom's external SPI bridge:

  1. Unix Domain Socket (recommended for containers / K8s Sidecar):
       python3 examples/plugins/python_uds_plugin.py --unix /run/sandloom/cred.sock
       SANDBOX_CREDENTIAL_BROKER=unix:///run/sandloom/cred.sock ./sandloom

  2. Persistent stdio child process (zero socket setup):
       SANDBOX_CREDENTIAL_BROKER="exec:python3 examples/plugins/python_uds_plugin.py --stdio" ./sandloom
"""

from __future__ import annotations

import argparse
import http.server
import json
import os
import socketserver
import sys


def handle_rpc(req: dict) -> dict:
    method = req.get("method")
    params = req.get("params") or {}

    if method == "ResolveEnv":
        sandbox_id = params.get("sandbox_id", "")
        sensitive = params.get("sensitive_env") or {}
        # Replace with your internal KMS / Vault / STS lookup.
        resolved = {k: f"resolved({sandbox_id}):{v}" for k, v in sensitive.items()}
        return {"ok": True, "result": {"env": resolved}}

    if method == "Emit":
        # Example TelemetrySink handler: forward structured JSON logs anywhere.
        return {"ok": True}

    return {"ok": False, "error": "UNKNOWN_METHOD", "message": f"unsupported method {method}"}


class UnixHTTPServer(socketserver.UnixStreamServer):
    allow_reuse_address = True


class RPCHandler(http.server.BaseHTTPRequestHandler):
    def log_message(self, fmt: str, *args: object) -> None:
        pass

    def do_POST(self) -> None:
        if self.path != "/spi/v1/call":
            self.send_response(404)
            self.end_headers()
            return
        length = int(self.headers.get("Content-Length", "0"))
        req = json.loads(self.rfile.read(length).decode("utf-8"))
        resp = handle_rpc(req)
        body = json.dumps(resp).encode("utf-8")
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)


def serve_stdio() -> None:
    for line in sys.stdin:
        line = line.strip()
        if not line:
            continue
        resp = handle_rpc(json.loads(line))
        sys.stdout.write(json.dumps(resp) + "\n")
        sys.stdout.flush()


def serve_unix(sock_path: str) -> None:
    os.makedirs(os.path.dirname(sock_path) or ".", exist_ok=True)
    if os.path.exists(sock_path):
        os.remove(sock_path)
    srv = UnixHTTPServer(sock_path, RPCHandler)
    os.chmod(sock_path, 0o600)
    srv.serve_forever()


def main() -> None:
    parser = argparse.ArgumentParser(description="Sandloom cross-language SPI plugin example")
    group = parser.add_mutually_exclusive_group(required=True)
    group.add_argument("--unix", help="Listen on a Unix Domain Socket path")
    group.add_argument("--stdio", action="store_true", help="Serve JSON-lines over stdin/stdout")
    args = parser.parse_args()
    if args.stdio:
        serve_stdio()
    else:
        serve_unix(args.unix)


if __name__ == "__main__":
    main()
