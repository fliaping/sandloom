"""LayerFS as an optional distributed filesystem for sandbox workspaces.

With the LayerFS backend, each sandbox's /workspace is a LayerFS workspace
mounted by the sandbox UID itself (host mode, FUSE through the setuid
fusermount3, no allow_other). The mount is served only to that UID, so the
per-sandbox UID separation Sandloom already relies on also separates the
mounts, and the root worker reaches the files only through a helper that drops
to the sandbox UID (see uid_helper).

In a container without CAP_SYS_ADMIN (default Docker capabilities plus
--device /dev/fuse and seccomp=unconfined), the root worker uses its existing
CAP_SETUID/CAP_SETGID before starting threads to enter an identity-mapped user
and mount namespace (CLONE_NEWUSER | CLONE_NEWNS). Inside that namespace,
CAP_SYS_ADMIN is scoped strictly to the child user namespace, sandbox UIDs keep
their real non-root values, and setuid fusermount3 mounts FUSE without needing
--cap-add SYS_ADMIN or --privileged.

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

import ctypes
import grp
import hashlib
import json
import logging
import os
import platform
import pwd
import shutil
import subprocess
import sys
import threading
from pathlib import Path
from typing import Any

from .uid_helper import run_as_uid

logger = logging.getLogger(__name__)

BRANCH = "work"
WORKSPACE = f"host:{BRANCH}"
CALL_TIMEOUT_SECONDS = 120.0

# Linux capability numbers from <linux/capability.h> and clone flags from <sched.h>.
_CAP_SETGID = 6
_CAP_SETUID = 7
_CAP_SYS_ADMIN = 21
_CLONE_NEWNS = 0x00020000
_CLONE_NEWUSER = 0x10000000

_PASSWD_LOCK = threading.Lock()
_IN_FUSE_USERNS = False


class LayerfsError(RuntimeError):
    """A LayerFS call failed. The message is a Sandloom error code."""


def has_effective_capability(
    capability: int, status_path: Path = Path("/proc/self/status")
) -> bool:
    """Whether ``capability`` is set in CapEff of ``status_path``."""
    try:
        status = status_path.read_text(encoding="utf-8")
    except OSError:
        return False
    for line in status.splitlines():
        if line.startswith("CapEff:"):
            try:
                mask = int(line.split(":", 1)[1].strip(), 16)
            except ValueError:
                return False
            return bool(mask & (1 << capability))
    return False


def _thread_count(status_path: Path = Path("/proc/self/status")) -> int:
    try:
        status = status_path.read_text(encoding="utf-8")
    except OSError:
        return 1
    for line in status.splitlines():
        if line.startswith("Threads:"):
            try:
                return int(line.split(":", 1)[1].strip())
            except ValueError:
                return 1
    return 1


def _identity_id_map(raw_map: str) -> str:
    """Build a 1:1 child-to-parent uid_map/gid_map covering every mapped range."""
    lines: list[str] = []
    for line in raw_map.splitlines():
        parts = line.split()
        if len(parts) != 3:
            continue
        inside, _outside, length = parts
        lines.append(f"{inside} {inside} {length}")
    return "\n".join(lines) + ("\n" if lines else "")


def _id_map_covers(raw_map: str, uid_start: int, uid_end: int) -> bool:
    """Whether ``raw_map`` maps 0 and every id in [uid_start, uid_end]."""
    ranges: list[tuple[int, int]] = []
    for line in raw_map.splitlines():
        parts = line.split()
        if len(parts) != 3:
            continue
        try:
            start = int(parts[0])
            length = int(parts[2])
        except ValueError:
            continue
        if length > 0:
            ranges.append((start, start + length - 1))
    if not ranges:
        return False
    ranges.sort()
    merged: list[tuple[int, int]] = [ranges[0]]
    for lo, hi in ranges[1:]:
        prev_lo, prev_hi = merged[-1]
        if lo <= prev_hi + 1:
            merged[-1] = (prev_lo, max(prev_hi, hi))
        else:
            merged.append((lo, hi))

    def covers(lo: int, hi: int) -> bool:
        return any(r_lo <= lo and hi <= r_hi for r_lo, r_hi in merged)

    if not covers(0, 0):
        return False
    if uid_end >= uid_start and not covers(uid_start, uid_end):
        return False
    return True


def ensure_fuse_mount_capability(*, uid_start: int = 1, uid_end: int = 0) -> str:
    """Ensure setuid fusermount3 can mount FUSE, entering a userns if needed.

    Returns ``"cap_sys_admin"`` when the process already has CAP_SYS_ADMIN in
    its current namespace, or ``"userns"`` when it entered an identity-mapped
    user+mount namespace so FUSE mounts work without ``--cap-add SYS_ADMIN``.
    """
    global _IN_FUSE_USERNS
    if _IN_FUSE_USERNS:
        return "userns"
    if sys.platform != "linux" or not Path("/proc/self/status").exists():
        return "cap_sys_admin"
    if has_effective_capability(_CAP_SYS_ADMIN):
        return "cap_sys_admin"
    if os.geteuid() != 0:
        raise LayerfsError("SANDBOX_LAYERFS_REQUIRES_ROOT")
    if not (
        has_effective_capability(_CAP_SETUID) and has_effective_capability(_CAP_SETGID)
    ):
        raise LayerfsError(
            "SANDBOX_LAYERFS_CAP_SYS_ADMIN_REQUIRED: missing CAP_SYS_ADMIN and cannot create "
            "an identity-mapped user namespace without CAP_SETUID and CAP_SETGID"
        )
    if _thread_count() > 1:
        raise LayerfsError(
            "SANDBOX_LAYERFS_USERNS_REQUIRES_SINGLE_THREAD: process is already multithreaded; "
            "start via `python -m agent_sandbox.main` or pass --cap-add SYS_ADMIN"
        )
    try:
        outer_uid_map = Path("/proc/self/uid_map").read_text(encoding="utf-8")
        outer_gid_map = Path("/proc/self/gid_map").read_text(encoding="utf-8")
    except OSError as exc:
        raise LayerfsError(f"SANDBOX_LAYERFS_USERNS_FAILED: {exc}") from exc
    if not _id_map_covers(outer_uid_map, uid_start, uid_end) or not _id_map_covers(
        outer_gid_map, uid_start, uid_end
    ):
        raise LayerfsError(
            f"SANDBOX_LAYERFS_UID_MAP_TOO_SMALL: container id map does not cover "
            f"root and sandbox UID range {uid_start}-{uid_end}"
        )
    child_uid_map = _identity_id_map(outer_uid_map)
    child_gid_map = _identity_id_map(outer_gid_map)

    libc = ctypes.CDLL("libc.so.6", use_errno=True)
    r_unshared, w_unshared = os.pipe()
    r_mapped, w_mapped = os.pipe()
    parent_pid = os.getpid()
    child = os.fork()
    if child == 0:
        os.close(w_unshared)
        os.close(r_mapped)
        try:
            signal_byte = os.read(r_unshared, 1)
            if signal_byte == b"U":
                Path(f"/proc/{parent_pid}/uid_map").write_text(child_uid_map, encoding="utf-8")
                Path(f"/proc/{parent_pid}/gid_map").write_text(child_gid_map, encoding="utf-8")
                os.write(w_mapped, b"K")
        except BaseException as exc:
            try:
                os.write(w_mapped, f"E:{exc}".encode(errors="replace")[:512])
            except OSError:
                pass
        finally:
            os.close(r_unshared)
            os.close(w_mapped)
        os._exit(0)

    os.close(r_unshared)
    os.close(w_mapped)
    try:
        rc = libc.unshare(_CLONE_NEWUSER | _CLONE_NEWNS)
        err = ctypes.get_errno()
        if rc != 0:
            os.write(w_unshared, b"F")
            os.close(w_unshared)
            os.close(r_mapped)
            os.waitpid(child, 0)
            raise LayerfsError(
                f"SANDBOX_LAYERFS_USERNS_FAILED: unshare(CLONE_NEWUSER|CLONE_NEWNS) failed: "
                f"{os.strerror(err)}"
            )
        os.write(w_unshared, b"U")
        os.close(w_unshared)
        reply = os.read(r_mapped, 512)
        os.close(r_mapped)
        os.waitpid(child, 0)
    except LayerfsError:
        raise
    except OSError as exc:
        raise LayerfsError(f"SANDBOX_LAYERFS_USERNS_FAILED: {exc}") from exc

    if reply != b"K":
        detail = reply.decode(errors="replace").removeprefix("E:") or "failed to write id maps"
        raise LayerfsError(f"SANDBOX_LAYERFS_USERNS_FAILED: {detail}")
    if not has_effective_capability(_CAP_SYS_ADMIN):
        raise LayerfsError(
            "SANDBOX_LAYERFS_USERNS_NO_CAPS: new user namespace has no CAP_SYS_ADMIN "
            "(check kernel.apparmor_restrict_unprivileged_userns or pass --cap-add SYS_ADMIN)"
        )
    _IN_FUSE_USERNS = True
    return "userns"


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


def _append_line(path: str, line: str) -> None:
    needs_newline = False
    try:
        with open(path, "rb") as existing:
            existing.seek(0, os.SEEK_END)
            if existing.tell() > 0:
                existing.seek(-1, os.SEEK_END)
                needs_newline = existing.read(1) != b"\n"
    except OSError:
        pass
    with open(path, "a", encoding="utf-8") as stream:
        if needs_newline:
            stream.write("\n")
        stream.write(line)


def ensure_passwd_entry(uid: int) -> None:
    """fusermount3 refuses a UID that has no passwd entry; add one if missing."""
    with _PASSWD_LOCK:
        need_passwd = False
        need_group = False
        try:
            pwd.getpwuid(uid)
        except KeyError:
            need_passwd = True
        try:
            grp.getgrgid(uid)
        except KeyError:
            need_group = True
        if not need_passwd and not need_group:
            return
        name = f"sbx{uid}"
        try:
            if need_passwd:
                _append_line(
                    "/etc/passwd",
                    f"{name}:x:{uid}:{uid}:Sandloom sandbox:/nonexistent:/usr/sbin/nologin\n",
                )
            if need_group:
                _append_line("/etc/group", f"{name}:x:{uid}:\n")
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
        uid_start: int = 1,
        uid_end: int = 0,
    ) -> None:
        self.binary = Path(binary)
        self.home_root = Path(home_root)
        self.store = store
        self.postgres_url = postgres_url
        self.postgres_user = postgres_user
        self.postgres_password = postgres_password
        self.setpriv_path = str(setpriv_path)
        self.uid_start = uid_start
        self.uid_end = uid_end
        self.mount_mode: str = "userns" if _IN_FUSE_USERNS else "cap_sys_admin"
        self._ready_uids: set[int] = set()
        self._uid_locks_guard = threading.Lock()
        self._uid_locks: dict[int, threading.RLock] = {}

    @property
    def shared(self) -> bool:
        return bool(self.postgres_url)

    @property
    def trusted_executables(self) -> frozenset[str]:
        """Resolved executable paths of LayerFS binaries that run as sandbox UIDs."""
        resolved = self.binary.resolve()
        return frozenset(
            {
                str(resolved),
                str(
                    resolved.parent.parent
                    / "bundle"
                    / f"linux-{platform.machine()}"
                    / "layerfs-daemon"
                ),
                str(resolved.parent / "layerfs-daemon"),
            }
        )

    def _uid_lock(self, uid: int) -> threading.RLock:
        with self._uid_locks_guard:
            lock = self._uid_locks.get(uid)
            if lock is None:
                lock = threading.RLock()
                self._uid_locks[uid] = lock
            return lock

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
        with self._uid_lock(uid):
            if uid in self._ready_uids:
                return
            ensure_passwd_entry(uid)
            home = self.home_for(uid)
            if not (home / "home" / "layerfs.json").exists():
                home.mkdir(parents=True, exist_ok=True)
                if os.geteuid() == 0:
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
            with self._uid_lock(uid):
                self._run(uid, "store", "upgrade", self.store, check=False)

    def check(self) -> None:
        """Fail startup early when the binary, FUSE, or mount capability is unusable."""
        if not self.binary.is_file():
            raise LayerfsError(f"SANDBOX_LAYERFS_BINARY_MISSING: {self.binary}")
        if not os.path.exists("/dev/fuse"):
            raise LayerfsError("SANDBOX_LAYERFS_NO_FUSE_DEVICE: /dev/fuse is not available")
        if shutil.which("fusermount3") is None:
            raise LayerfsError("SANDBOX_LAYERFS_NO_FUSERMOUNT: install fuse3")
        self.mount_mode = ensure_fuse_mount_capability(
            uid_start=self.uid_start, uid_end=self.uid_end
        )
        self.home_root.mkdir(parents=True, exist_ok=True)

    # ── projects ──

    def _project(self, sandbox_id: str) -> str:
        return f"{self.store}/{project_name(sandbox_id)}"

    def ensure_project(self, sandbox_id: str, uid: int) -> None:
        with self._uid_lock(uid):
            self._prepare_uid(uid)
            project = self._project(sandbox_id)
            code, out, err = self._run(uid, "project", "get", project, check=False)
            if code != 0 and self._error_code(out, err) == "NotFound":
                self.refresh_projects(uid)
                code, out, err = self._run(uid, "project", "get", project, check=False)
            if code == 0:
                code, out, err = self._run(uid, "branch", "get", project, BRANCH, check=False)
                if code != 0:
                    code, out, err = self._run(
                        uid, "branch", "fork", project, BRANCH, "main", check=False
                    )
                    if code != 0 and self._error_code(out, err) != "Exists":
                        logger.error("layerfs branch fork failed: %s %s", out[-300:], err[-300:])
                        raise LayerfsError("SANDBOX_LAYERFS_PROJECT_FAILED")
                return
            empty = self.home_for(uid) / "empty-import"
            if not empty.exists():
                empty.mkdir(mode=0o700)
                if os.geteuid() == 0:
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
        with self._uid_lock(uid):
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
        with self._uid_lock(uid):
            if self.is_mounted(target):
                if self._mount_alive(uid, target):
                    return
                # The daemon died (worker restart, crash): the mount is left
                # behind as "Transport endpoint is not connected". Drop it and
                # mount the committed state again. Uncommitted writes are lost.
                self.unmount_target(uid, target, lazy_fallback=True)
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
        self.unmount_target(uid, target, lazy_fallback=True)
        self._run(uid, "workspace", "unmount", WORKSPACE, "--discard", "--force", check=False)

    def commit(self, uid: int, message: str = "sandloom") -> None:
        with self._uid_lock(uid):
            code, out, err = self._run(
                uid, "workspace", "commit", WORKSPACE, "-m", message, check=False
            )
            if code != 0:
                logger.error("layerfs commit failed: %s %s", out[-400:], err[-400:])
                raise LayerfsError("SANDBOX_LAYERFS_COMMIT_FAILED")

    def unmount(self, uid: int) -> None:
        with self._uid_lock(uid):
            code, out, err = self._run(uid, "workspace", "unmount", WORKSPACE, check=False)
            if code != 0 and self._error_code(out, err) not in {"NotFound"}:
                logger.warning("layerfs unmount failed: %s %s", out[-300:], err[-300:])

    def _fusermount_unmount(self, uid: int, target: Path, *, lazy: bool = False) -> int:
        fusermount_args = ["fusermount3", "-u", *(["-z"] if lazy else []), str(target)]
        command = (
            [
                self.setpriv_path,
                "--reuid",
                str(uid),
                "--regid",
                str(uid),
                "--clear-groups",
                "--",
                *fusermount_args,
            ]
            if os.geteuid() == 0
            else fusermount_args
        )
        done = subprocess.run(
            command,
            capture_output=True,
            timeout=30,
            check=False,
        )
        return done.returncode

    def unmount_target(
        self, uid: int, target: Path, *, lazy_fallback: bool = False
    ) -> None:
        with self._uid_lock(uid):
            if not self.is_mounted(target):
                return
            rc = self._fusermount_unmount(uid, target, lazy=False)
            if rc != 0 and lazy_fallback and self.is_mounted(target):
                self._fusermount_unmount(uid, target, lazy=True)

    def delete_project(self, sandbox_id: str, uid: int) -> None:
        with self._uid_lock(uid):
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
            "mount_mode": self.mount_mode,
        }
