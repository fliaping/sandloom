"""LayerFS as an optional distributed filesystem for sandbox workspaces.

With the LayerFS backend, each sandbox's /workspace is a LayerFS workspace
mounted by the sandbox UID itself (host mode, FUSE through the setuid
fusermount3, no allow_other). The mount is served only to that UID, so the
per-sandbox UID separation Sandloom already relies on also separates the
mounts, and the root worker reaches the files only through a helper that drops
to the sandbox UID (see uid_helper).

Each sandbox owns one LayerFS project, named from a hash of its id, with one
branch "work". A PostgreSQL Store shared by every worker makes the committed
state visible to whichever worker resumes the sandbox:

    create   project init (empty) + branch fork, then mount
    exec     the command runs in the mount; afterwards the workspace is
             committed, so the Store holds what the command left
    suspend  commit, then unmount (the slot is released, the Store keeps it)
    resume   mount the branch again, here or on another worker
    release  unmount and delete the project

Uncommitted changes live in the mount on the worker that holds it. They are
committed after every exec and File API change; a worker that dies between
two commits loses what was written since the last one.
"""

from __future__ import annotations

import hashlib
import json
import logging
import os
import pwd
import shutil
import subprocess
import threading
from pathlib import Path
from typing import Any

from .uid_helper import run_as_uid

logger = logging.getLogger(__name__)

BRANCH = "work"
WORKSPACE = f"host:{BRANCH}"
CALL_TIMEOUT_SECONDS = 120.0


class LayerfsError(RuntimeError):
    """A LayerFS call failed. The message is a Sandloom error code."""


def _unescape_mount(value: str) -> str:
    return (
        value.replace("\\040", " ")
        .replace("\\011", "\t")
        .replace("\\012", "\n")
        .replace("\\134", "\\")
    )


def project_name(sandbox_id: str) -> str:
    """A LayerFS project name for a sandbox id.

    Sandbox ids may be up to 128 characters and contain ':' or upper case;
    LayerFS project names are at most 63 lowercase letters, digits, '_', '.'
    and '-', so the id is hashed.
    """
    return "sb-" + hashlib.sha256(sandbox_id.encode()).hexdigest()[:40]


def ensure_passwd_entry(uid: int) -> None:
    """fusermount3 refuses a UID that has no passwd entry; add one if missing."""
    try:
        pwd.getpwuid(uid)
        return
    except KeyError:
        pass
    name = f"sbx{uid}"
    try:
        with open("/etc/passwd", "a", encoding="utf-8") as stream:
            stream.write(f"{name}:x:{uid}:{uid}:Sandloom sandbox:/nonexistent:/usr/sbin/nologin\n")
        with open("/etc/group", "a", encoding="utf-8") as stream:
            stream.write(f"{name}:x:{uid}:\n")
    except OSError as exc:
        raise LayerfsError("SANDBOX_LAYERFS_PASSWD_UNWRITABLE") from exc


class LayerfsBackend:
    def __init__(
        self,
        *,
        binary: Path,
        home_root: Path,
        store: str,
        postgres_url: str = "",
        postgres_user: str = "",
        postgres_password: str = "",
        setpriv_path: Path | str = "/usr/bin/setpriv",
    ) -> None:
        self.binary = Path(binary)
        self.home_root = Path(home_root)
        self.store = store
        self.postgres_url = postgres_url
        self.postgres_user = postgres_user
        self.postgres_password = postgres_password
        self.setpriv_path = str(setpriv_path)
        self._ready_uids: set[int] = set()
        self._lock = threading.Lock()

    @property
    def shared(self) -> bool:
        return bool(self.postgres_url)

    # ── running the CLI as a sandbox UID ──

    def home_for(self, uid: int) -> Path:
        return self.home_root / f"uid-{uid}"

    def _run(
        self,
        uid: int,
        *args: str,
        stdin: bytes | None = None,
        check: bool = True,
    ) -> tuple[int, str, str]:
        home = self.home_for(uid)
        command = [
            self.setpriv_path,
            "--reuid",
            str(uid),
            "--regid",
            str(uid),
            "--clear-groups",
            "--",
        ]
        if os.geteuid() == uid:
            command = []
        elif os.geteuid() != 0:
            raise LayerfsError("SANDBOX_LAYERFS_REQUIRES_ROOT")
        command += [str(self.binary), *args, "--json"]
        env = {
            "PATH": os.environ.get("PATH", "/usr/bin:/bin"),
            "LAYERFS_ROOT": str(home),
            "LAYERFS_CALLER": f"sandloom_{uid}",
            "HOME": str(home),
        }
        try:
            done = subprocess.run(
                command,
                input=stdin,
                capture_output=True,
                timeout=CALL_TIMEOUT_SECONDS,
                env=env,
                check=False,
            )
        except (OSError, subprocess.TimeoutExpired) as exc:
            raise LayerfsError("SANDBOX_LAYERFS_UNAVAILABLE") from exc
        out = done.stdout.decode(errors="replace").strip()
        err = done.stderr.decode(errors="replace").strip()
        if check and done.returncode != 0:
            logger.warning("layerfs %s failed: %s %s", " ".join(args[:2]), out[-300:], err[-300:])
        return done.returncode, out, err

    @staticmethod
    def _error_code(out: str, err: str) -> str:
        for text in (out, err):
            start = text.find("{")
            if start >= 0:
                try:
                    data = json.loads(text[start:])
                except ValueError:
                    continue
                if isinstance(data, dict) and isinstance(data.get("error"), str):
                    return str(data["error"])
        for code in ("NotFound", "Exists", "Busy", "InUse", "Conflict"):
            if code in err or code in out:
                return code
        return ""

    def _prepare_uid(self, uid: int) -> None:
        with self._lock:
            if uid in self._ready_uids:
                return
            ensure_passwd_entry(uid)
            home = self.home_for(uid)
            if not (home / "home" / "layerfs.json").exists():
                home.mkdir(parents=True, exist_ok=True)
                os.chown(home, uid, uid)
                os.chmod(home, 0o700)
                code, out, err = self._run(uid, "home", "init", check=False)
                if code != 0 and self._error_code(out, err) != "Exists":
                    raise LayerfsError("SANDBOX_LAYERFS_HOME_FAILED")
            if self.postgres_url:
                code, out, err = self._run(
                    uid,
                    "store",
                    "connect",
                    self.store,
                    self.postgres_url,
                    "--user",
                    self.postgres_user,
                    "--password-stdin",
                    stdin=(self.postgres_password + "\n").encode(),
                    check=False,
                )
                if code != 0 and self._error_code(out, err) != "Exists":
                    logger.error("layerfs store connect failed: %s %s", out[-300:], err[-300:])
                    raise LayerfsError("SANDBOX_LAYERFS_STORE_UNAVAILABLE")
                code, out, err = self._run(
                    uid, "store", "attach", self.store, "--machine", "linux-host", check=False
                )
                if code != 0:
                    logger.error("layerfs store attach failed: %s %s", out[-300:], err[-300:])
                    raise LayerfsError("SANDBOX_LAYERFS_STORE_UNAVAILABLE")
            else:
                code, out, err = self._run(uid, "store", "create", self.store, check=False)
                if code != 0 and self._error_code(out, err) != "Exists":
                    raise LayerfsError("SANDBOX_LAYERFS_STORE_UNAVAILABLE")
            self._ready_uids.add(uid)

    def refresh_projects(self, uid: int) -> None:
        """Adopt projects other homes created in the shared Store.

        A home records the Store's projects when it connects, and does not see
        projects created later by another home until a store upgrade, which
        records them even when the format is already current.
        """
        if self.postgres_url:
            self._run(uid, "store", "upgrade", self.store, check=False)

    def check(self) -> None:
        """Fail startup early when the binary or FUSE is unusable."""
        if not self.binary.is_file():
            raise LayerfsError(f"SANDBOX_LAYERFS_BINARY_MISSING: {self.binary}")
        if not os.path.exists("/dev/fuse"):
            raise LayerfsError("SANDBOX_LAYERFS_NO_FUSE_DEVICE: /dev/fuse is not available")
        if shutil.which("fusermount3") is None:
            raise LayerfsError("SANDBOX_LAYERFS_NO_FUSERMOUNT: install fuse3")
        self.home_root.mkdir(parents=True, exist_ok=True)

    # ── projects ──

    def _project(self, sandbox_id: str) -> str:
        return f"{self.store}/{project_name(sandbox_id)}"

    def ensure_project(self, sandbox_id: str, uid: int) -> None:
        self._prepare_uid(uid)
        project = self._project(sandbox_id)
        code, out, err = self._run(uid, "project", "get", project, check=False)
        if code != 0 and self._error_code(out, err) == "NotFound":
            self.refresh_projects(uid)
            code, out, err = self._run(uid, "project", "get", project, check=False)
        if code == 0:
            code, out, err = self._run(uid, "branch", "get", project, BRANCH, check=False)
            if code != 0:
                self._run(uid, "branch", "fork", project, BRANCH, "main", check=False)
            return
        empty = self.home_for(uid) / "empty-import"
        if not empty.exists():
            empty.mkdir(mode=0o700)
            os.chown(empty, uid, uid)
        code, out, err = self._run(uid, "project", "init", project, str(empty), check=False)
        if code != 0 and self._error_code(out, err) != "Exists":
            # Another worker may have created it between our check and init.
            self.refresh_projects(uid)
            code2, _, _ = self._run(uid, "project", "get", project, check=False)
            if code2 != 0:
                logger.error("layerfs project init failed: %s %s", out[-300:], err[-300:])
                raise LayerfsError("SANDBOX_LAYERFS_PROJECT_FAILED")
        code, out, err = self._run(uid, "branch", "fork", project, BRANCH, "main", check=False)
        if code != 0 and self._error_code(out, err) != "Exists":
            raise LayerfsError("SANDBOX_LAYERFS_PROJECT_FAILED")

    def project_exists(self, sandbox_id: str, uid: int) -> bool:
        self._prepare_uid(uid)
        project = self._project(sandbox_id)
        code, out, err = self._run(uid, "project", "get", project, check=False)
        if code != 0 and self._error_code(out, err) == "NotFound":
            self.refresh_projects(uid)
            code, _, _ = self._run(uid, "project", "get", project, check=False)
        return code == 0

    # ── mounts ──

    @staticmethod
    def is_mounted(path: Path) -> bool:
        """Whether a filesystem is mounted at path.

        Read from mountinfo: the root worker cannot stat a mount that belongs
        to another UID, and os.path.ismount stats it.
        """
        target = os.path.join(os.path.realpath(path.parent), path.name)
        try:
            with open("/proc/self/mountinfo", encoding="utf-8") as stream:
                for line in stream:
                    fields = line.split()
                    if len(fields) > 4 and _unescape_mount(fields[4]) == target:
                        return True
        except OSError:
            return False
        return False

    def mount(self, sandbox_id: str, uid: int, target: Path) -> None:
        """Mount the sandbox's branch at target, which must be an empty directory."""
        if self.is_mounted(target):
            if self._mount_alive(uid, target):
                return
            # The daemon died (worker restart, crash): the mount is left
            # behind as "Transport endpoint is not connected". Drop it and
            # mount the committed state again. Uncommitted writes are lost.
            self.unmount_target(uid, target)
        self.ensure_project(sandbox_id, uid)
        project = self._project(sandbox_id)
        args = ("workspace", "mount", project, BRANCH, "--host", "--path", str(target))
        code, out, err = self._run(uid, *args, check=False)
        if code != 0:
            # A record left by a daemon that died, or a stale mount, can block
            # the mount; clear what this UID can clear and try once more.
            self._clear_stale(uid, target)
            code, out, err = self._run(uid, *args, check=False)
        if code != 0 or not self.is_mounted(target):
            logger.error("layerfs mount failed: %s %s", out[-400:], err[-400:])
            raise LayerfsError("SANDBOX_LAYERFS_MOUNT_FAILED")

    def _mount_alive(self, uid: int, target: Path) -> bool:
        try:
            return bool(
                run_as_uid(
                    self.setpriv_path, uid, {"op": "mounted", "path": str(target), "uid": uid}
                )
            )
        except Exception:
            return False

    def _clear_stale(self, uid: int, target: Path) -> None:
        self.unmount_target(uid, target, discard=True)
        self._run(uid, "workspace", "unmount", WORKSPACE, "--discard", "--force", check=False)

    def commit(self, uid: int, message: str = "sandloom") -> None:
        code, out, err = self._run(
            uid, "workspace", "commit", WORKSPACE, "-m", message, check=False
        )
        if code != 0:
            logger.error("layerfs commit failed: %s %s", out[-400:], err[-400:])
            raise LayerfsError("SANDBOX_LAYERFS_COMMIT_FAILED")

    def unmount(self, uid: int) -> None:
        code, out, err = self._run(uid, "workspace", "unmount", WORKSPACE, check=False)
        if code != 0 and self._error_code(out, err) not in {"NotFound"}:
            logger.warning("layerfs unmount failed: %s %s", out[-300:], err[-300:])

    def unmount_target(self, uid: int, target: Path, *, discard: bool = False) -> None:
        if not self.is_mounted(target):
            return
        subprocess.run(
            [
                self.setpriv_path,
                "--reuid",
                str(uid),
                "--regid",
                str(uid),
                "--clear-groups",
                "--",
                "fusermount3",
                "-u",
                str(target),
            ]
            if os.geteuid() == 0
            else ["fusermount3", "-u", str(target)],
            capture_output=True,
            timeout=30,
            check=False,
        )

    def delete_project(self, sandbox_id: str, uid: int) -> None:
        self._prepare_uid(uid)
        project = self._project(sandbox_id)
        self._run(uid, "workspace", "unmount", WORKSPACE, "--discard", "--force", check=False)
        code, out, err = self._run(uid, "project", "delete", project, check=False)
        if code != 0 and self._error_code(out, err) == "NotFound":
            self.refresh_projects(uid)
            self._run(uid, "project", "delete", project, check=False)

    def describe(self) -> dict[str, Any]:
        return {
            "backend": "layerfs",
            "store": "postgresql" if self.postgres_url else "sqlite",
            "shared_across_workers": self.shared,
        }
