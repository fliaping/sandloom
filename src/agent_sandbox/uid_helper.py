"""Run workspace filesystem operations as the sandbox UID.

A LayerFS workspace is a FUSE mount made by the sandbox UID without
allow_other, so the kernel lets only that UID (and processes that entered
through it) touch it; the root worker itself gets EACCES. Every operation the
worker performs on such a workspace therefore runs in a short-lived child that
drops to the sandbox UID with setpriv. The child keeps the descriptor-relative,
no-follow access of the workspace module, and running as the sandbox UID only
narrows what it can reach.
"""

from __future__ import annotations

import base64
import json
import os
import subprocess
import sys
from pathlib import Path
from typing import Any

from .archive import ArchiveError, ArchiveLimits, snapshot_directory
from .supervisor import disk_usage
from .workspace import WorkspaceFiles, open_directory

HELPER_TIMEOUT_SECONDS = 600.0


class UidHelperError(RuntimeError):
    pass


class SourceOpenError(OSError):
    """The helper could not open the requested source directory."""


def run_as_uid(
    setpriv_path: Path | str,
    uid: int,
    request: dict[str, Any],
    *,
    timeout: float = HELPER_TIMEOUT_SECONDS,
) -> Any:
    """Execute one helper request as the given uid and return its result.

    Raises ValueError for the client errors WorkspaceFiles reports, and
    UidHelperError when the child itself failed.
    """
    command = [sys.executable, "-m", "agent_sandbox.uid_helper"]
    if os.geteuid() == 0 and uid != 0:
        command = [
            str(setpriv_path),
            "--reuid",
            str(uid),
            "--regid",
            str(uid),
            "--clear-groups",
            "--no-new-privs",
            "--",
            *command,
        ]
    elif os.geteuid() != uid:
        raise UidHelperError("cannot drop to the sandbox UID without root")
    env = {
        "PATH": os.environ.get("PATH", "/usr/bin:/bin"),
        "PYTHONPATH": os.pathsep.join(p for p in sys.path if p),
        "PYTHONDONTWRITEBYTECODE": "1",
    }
    try:
        completed = subprocess.run(
            command,
            input=json.dumps(request).encode(),
            capture_output=True,
            timeout=timeout,
            env=env,
            check=False,
        )
    except subprocess.TimeoutExpired as exc:
        raise UidHelperError("workspace helper timed out") from exc
    raw_out = completed.stdout.decode(errors="replace").strip()
    if not raw_out:
        detail = completed.stderr.decode(errors="replace")[-500:].strip()
        raise UidHelperError(
            f"workspace helper exited with {completed.returncode}: {detail or 'no output'}"
        )
    try:
        response = json.loads(raw_out)
    except ValueError as exc:
        raise UidHelperError(
            f"workspace helper failed: {completed.stderr.decode(errors='replace')[-500:]}"
        ) from exc
    if response.get("ok"):
        return response.get("result")
    kind = response.get("error")
    message = str(response.get("message", "workspace operation failed"))
    if kind == "ValueError":
        raise ValueError(message)
    if kind == "ArchiveError":
        raise ArchiveError(message)
    if kind == "SourceOpenError":
        raise SourceOpenError(message)
    if kind == "RuntimeError":
        raise RuntimeError(message)
    raise UidHelperError(f"{kind}: {message}")


def _dispatch(request: dict[str, Any]) -> Any:
    op = request["op"]
    uid = int(request["uid"])
    if op == "disk_usage":
        return disk_usage(Path(request["root"]))
    if op == "archive":
        limits = ArchiveLimits(**request["limits"]) if request.get("limits") else ArchiveLimits()
        try:
            ctx = open_directory(Path(request["root"]), tuple(request.get("parts", ())))
            directory = ctx.__enter__()
        except OSError as exc:
            raise SourceOpenError(str(exc)) from exc
        try:
            digest, size = snapshot_directory(directory, Path(request["archive"]), limits)
        finally:
            ctx.__exit__(None, None, None)
        return {"digest": digest, "size_bytes": size}
    if op == "mounted":
        # Whether the workspace directory is a live mount served to this UID.
        if not os.path.ismount(request["path"]):
            return False
        try:
            with os.scandir(request["path"]) as scan:
                next(iter(scan), None)
        except OSError:
            return False
        return True
    files = WorkspaceFiles(Path(request["workspace"]), uid)
    if op == "read":
        return base64.b64encode(files.read(request["path"], int(request["limit"]))).decode()
    if op == "write":
        files.write(request["path"], base64.b64decode(request["content"], validate=True))
        return None
    if op == "list":
        entries, total, has_more = files.list(
            request["path"], limit=int(request["limit"]), offset=int(request["offset"])
        )
        return {"entries": entries, "total": total, "has_more": has_more}
    if op == "mkdir":
        files.mkdir(request["path"], parents=bool(request["parents"]))
        return None
    if op == "delete":
        files.delete(request["path"], recursive=bool(request["recursive"]))
        return None
    if op == "move":
        files.move(request["source"], request["destination"], overwrite=bool(request["overwrite"]))
        return None
    raise ValueError(f"unknown helper operation {op}")


def main() -> None:
    request = json.loads(sys.stdin.buffer.read().decode())
    try:
        result = _dispatch(request)
    except Exception as exc:  # reported to the parent, never raised as a traceback
        sys.stdout.write(
            json.dumps({"ok": False, "error": type(exc).__name__, "message": str(exc)})
        )
        return
    sys.stdout.write(json.dumps({"ok": True, "result": result}))


if __name__ == "__main__":
    main()
