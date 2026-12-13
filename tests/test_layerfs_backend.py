"""LayerFS workspace backend: naming, userns setup, mount detection, helper, and lifecycle.

These tests need neither FUSE nor the LayerFS binary; the Docker verification in
docs/LAYERFS.md covers real mounts.
"""

from __future__ import annotations

import base64
import os
import re
from pathlib import Path
from types import SimpleNamespace

import pytest

from agent_sandbox import layerfs as layerfs_module
from agent_sandbox.archive import ArchiveError
from agent_sandbox.layerfs import (
    LayerfsBackend,
    _id_map_covers,
    _identity_id_map,
    ensure_fuse_mount_capability,
    has_effective_capability,
    project_name,
)
from agent_sandbox.runtime import DormantSandbox, LocalSandbox
from agent_sandbox.uid_helper import SourceOpenError, run_as_uid


def test_project_name_is_a_valid_layerfs_name_and_stable() -> None:
    for sandbox_id in ("agent-1", "A:B", "x" * 128, "Mixed.Case_id"):
        name = project_name(sandbox_id)
        assert re.fullmatch(r"[a-z0-9]([a-z0-9._-]*[a-z0-9])?", name)
        assert len(name) <= 63
        assert name == project_name(sandbox_id)
    assert project_name("agent-1") != project_name("agent-2")


def _backend(tmp_path: Path) -> LayerfsBackend:
    return LayerfsBackend(binary=tmp_path / "layerfs", home_root=tmp_path / "homes", store="s")


def test_is_mounted_reads_mountinfo_and_unescapes_spaces(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    target = tmp_path / "with space" / "workspace"
    target.parent.mkdir()
    escaped = str(target).replace(" ", "\\040")
    mountinfo = tmp_path / "mountinfo"
    mountinfo.write_text(
        "36 25 0:32 / / rw - ext4 /dev/root rw\n"
        f"40 36 0:50 / {escaped} rw,nosuid - fuse layerfs rw,user_id=1000\n"
    )
    real_open = open

    def fake_open(path, *args, **kwargs):  # type: ignore[no-untyped-def]
        if path == "/proc/self/mountinfo":
            return real_open(mountinfo, *args, **kwargs)
        return real_open(path, *args, **kwargs)

    monkeypatch.setattr(layerfs_module, "open", fake_open, raising=False)
    assert LayerfsBackend.is_mounted(target)
    assert not LayerfsBackend.is_mounted(tmp_path / "with space")
    assert not LayerfsBackend.is_mounted(target.parent / "other")


def test_describe_reports_store_sharing_and_mount_mode(tmp_path: Path) -> None:
    assert _backend(tmp_path).describe() == {
        "backend": "layerfs",
        "store": "sqlite",
        "shared_across_workers": False,
        "mount_mode": "cap_sys_admin",
    }
    shared = LayerfsBackend(
        binary=tmp_path / "l", home_root=tmp_path, store="s", postgres_url="postgres://db/x"
    )
    assert shared.describe()["shared_across_workers"] is True
    assert shared.describe()["store"] == "postgresql"


def test_check_fails_without_the_binary(tmp_path: Path) -> None:
    with pytest.raises(layerfs_module.LayerfsError, match="SANDBOX_LAYERFS_BINARY_MISSING"):
        _backend(tmp_path).check()


def test_id_map_helpers_cover_single_and_split_ranges() -> None:
    full = "         0          0 4294967295\n"
    assert _identity_id_map(full) == "0 0 4294967295\n"
    assert _id_map_covers(full, 20000, 59999)

    remapped = "0 100000 65536\n"
    assert _identity_id_map(remapped) == "0 0 65536\n"
    assert _id_map_covers(remapped, 20000, 59999)
    assert not _id_map_covers(remapped, 20000, 70000)

    split = "0 0 1000\n1000 1000 60000\n"
    assert _identity_id_map(split) == "0 0 1000\n1000 1000 60000\n"
    assert _id_map_covers(split, 20000, 59999)
    assert not _id_map_covers("1000 1000 60000\n", 20000, 59999)


def test_has_effective_capability_reads_cap_eff(tmp_path: Path) -> None:
    status = tmp_path / "status"
    # Docker default CapEff: has CAP_SETGID (6) and CAP_SETUID (7), lacks CAP_SYS_ADMIN (21).
    status.write_text("Name:\tpython\nCapEff:\t00000000a80425fb\n")
    assert has_effective_capability(layerfs_module._CAP_SETGID, status)
    assert has_effective_capability(layerfs_module._CAP_SETUID, status)
    assert not has_effective_capability(layerfs_module._CAP_SYS_ADMIN, status)

    status.write_text("Name:\tpython\nCapEff:\t00000000a82425fb\n")
    assert has_effective_capability(layerfs_module._CAP_SYS_ADMIN, status)


def test_ensure_fuse_mount_capability_guards(monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setattr(layerfs_module, "_IN_FUSE_USERNS", False)
    monkeypatch.setattr(layerfs_module.sys, "platform", "linux")
    monkeypatch.setattr(Path, "exists", lambda self: True)

    # Already has CAP_SYS_ADMIN: direct mode without entering userns.
    monkeypatch.setattr(layerfs_module, "has_effective_capability", lambda cap: cap == 21)
    assert ensure_fuse_mount_capability(uid_start=20000, uid_end=59999) == "cap_sys_admin"

    # Lacks CAP_SYS_ADMIN and CAP_SETUID/CAP_SETGID: fails clearly.
    monkeypatch.setattr(layerfs_module, "has_effective_capability", lambda cap: False)
    monkeypatch.setattr(layerfs_module.os, "geteuid", lambda: 0)
    with pytest.raises(layerfs_module.LayerfsError, match="SANDBOX_LAYERFS_CAP_SYS_ADMIN_REQUIRED"):
        ensure_fuse_mount_capability(uid_start=20000, uid_end=59999)

    # Multithreaded process cannot unshare(CLONE_NEWUSER): fails with actionable hint.
    monkeypatch.setattr(
        layerfs_module,
        "has_effective_capability",
        lambda cap: cap in {layerfs_module._CAP_SETUID, layerfs_module._CAP_SETGID},
    )
    monkeypatch.setattr(layerfs_module, "_thread_count", lambda: 4)
    with pytest.raises(
        layerfs_module.LayerfsError, match="SANDBOX_LAYERFS_USERNS_REQUIRES_SINGLE_THREAD"
    ):
        ensure_fuse_mount_capability(uid_start=20000, uid_end=59999)


def _helper(op: str, workspace: Path, **kwargs: object) -> object:
    return run_as_uid(
        "/usr/bin/setpriv",
        os.geteuid(),
        {"op": op, "workspace": str(workspace), "uid": os.geteuid(), **kwargs},
    )


def test_uid_helper_file_operations_round_trip(tmp_path: Path) -> None:
    ws = tmp_path / "workspace"
    ws.mkdir()
    _helper("mkdir", ws, path="d", parents=True)
    _helper("write", ws, path="d/a.txt", content=base64.b64encode(b"hello").decode())
    assert base64.b64decode(str(_helper("read", ws, path="d/a.txt", limit=100))) == b"hello"
    listed = _helper("list", ws, path="/", limit=10, offset=0)
    assert isinstance(listed, dict)
    assert [e["name"] for e in listed["entries"]] == ["d"]
    _helper("move", ws, source="d/a.txt", destination="b.txt", overwrite=False)
    _helper("delete", ws, path="d", recursive=True)
    assert sorted(p.name for p in ws.iterdir()) == ["b.txt"]
    assert int(_helper("disk_usage", ws, root=str(ws))) >= 0  # type: ignore[arg-type]
    assert _helper("mounted", ws, path=str(ws)) is False


def test_uid_helper_refuses_symlink_escape(tmp_path: Path) -> None:
    ws = tmp_path / "workspace"
    ws.mkdir()
    outside = tmp_path / "secret.txt"
    outside.write_text("secret")
    (ws / "link").symlink_to(outside)
    with pytest.raises(ValueError):
        _helper("read", ws, path="link", limit=100)
    with pytest.raises(ValueError):
        _helper("read", ws, path="../secret.txt", limit=100)


def test_uid_helper_archive_distinguishes_source_open_and_limit_errors(tmp_path: Path) -> None:
    root = tmp_path / "sb"
    ws = root / "workspace"
    ws.mkdir(parents=True)
    (ws / "a.txt").write_bytes(b"hello world")
    archive = tmp_path / "out.tar.gz"

    with pytest.raises(SourceOpenError):
        run_as_uid(
            "/usr/bin/setpriv",
            os.geteuid(),
            {
                "op": "archive",
                "uid": os.geteuid(),
                "root": str(root),
                "parts": ["workspace", "missing"],
                "archive": str(archive),
            },
        )

    with pytest.raises(ArchiveError):
        run_as_uid(
            "/usr/bin/setpriv",
            os.geteuid(),
            {
                "op": "archive",
                "uid": os.geteuid(),
                "root": str(root),
                "parts": ["workspace"],
                "archive": str(archive),
                "limits": {
                    "max_source_bytes": 1,
                    "max_archive_bytes": None,
                    "max_entries": 100,
                    "max_depth": 10,
                    "timeout_seconds": 30.0,
                },
            },
        )


def test_commit_is_skipped_when_workspace_is_not_a_layerfs_mount(tmp_path: Path) -> None:
    from agent_sandbox.runtime import SandboxRuntime

    calls: list[int] = []
    live = {tmp_path / "live" / "workspace"}

    class Fake:
        def is_mounted(self, path: Path) -> bool:
            return path in live

        def commit(self, uid: int, message: str = "") -> None:
            calls.append(uid)

    runtime = SandboxRuntime.__new__(SandboxRuntime)
    runtime.layerfs = Fake()  # type: ignore[assignment]
    # Startup toolchain probes run in an ordinary directory.
    runtime._layerfs_commit(
        LocalSandbox(sandbox_id="probe", generation=1, uid=20000, root=tmp_path / "probe")
    )
    assert calls == []
    runtime._layerfs_commit(
        LocalSandbox(sandbox_id="live", generation=1, uid=5678, root=tmp_path / "live")
    )
    assert calls == [5678]


def test_commit_is_a_no_op_without_the_backend(tmp_path: Path) -> None:
    from agent_sandbox.runtime import SandboxRuntime

    runtime = SandboxRuntime.__new__(SandboxRuntime)
    runtime.layerfs = None
    runtime._layerfs_commit(LocalSandbox(sandbox_id="x", generation=1, uid=1, root=tmp_path))


def test_remove_sandbox_deletes_layerfs_project_for_evicted_dormant(tmp_path: Path) -> None:
    from agent_sandbox.runtime import SandboxRuntime

    deleted: list[tuple[str, int]] = []

    class FakeLayerfs:
        def is_mounted(self, path: Path) -> bool:
            return False

        def delete_project(self, sandbox_id: str, uid: int) -> None:
            deleted.append((sandbox_id, uid))

    runtime = SandboxRuntime.__new__(SandboxRuntime)
    runtime.settings = SimpleNamespace(workspace_root=tmp_path)  # type: ignore[assignment]
    runtime.sandboxes = {}
    runtime.last_active_at = {}
    runtime.dormant = {
        "sb-evicted": DormantSandbox(
            sandbox_id="sb-evicted",
            generation=2,
            uid=20456,
            suspended_at=0.0,
            snapshot=True,
            evicted=True,
        )
    }
    runtime._attached_templates = {}
    runtime.layerfs = FakeLayerfs()  # type: ignore[assignment]

    # Root directory does not exist because the dormant copy was evicted.
    runtime._remove_sandbox("sb-evicted", delete_files=True)
    assert deleted == [("sb-evicted", 20456)]


def test_suspend_keeps_layerfs_mounted_when_snapshot_unavailable(tmp_path: Path) -> None:
    from agent_sandbox.runtime import SandboxRuntime

    events: list[str] = []

    class FakeLayerfs:
        def commit(self, uid: int, message: str = "") -> None:
            events.append("commit")

        def unmount(self, uid: int) -> None:
            events.append("unmount")

        def unmount_target(self, uid: int, target: Path, *, lazy_fallback: bool = False) -> None:
            events.append("unmount_target")

    root = tmp_path / "sb-1"
    (root / "workspace").mkdir(parents=True)
    runtime = SandboxRuntime.__new__(SandboxRuntime)
    runtime.settings = SimpleNamespace(
        workspace_root=tmp_path,
        template_cache_root=tmp_path / ".tpl",
    )  # type: ignore[assignment]
    runtime._destroying = set()
    runtime.sandboxes = {"sb-1": LocalSandbox("sb-1", 1, 20001, root)}
    runtime.dormant = {}
    runtime.processes = {}
    runtime.cgroups = SimpleNamespace(sandbox_processes=lambda sid: [])  # type: ignore[assignment]
    runtime.templates = SimpleNamespace(object_store=None)  # type: ignore[assignment]
    runtime.layerfs = FakeLayerfs()  # type: ignore[assignment]

    with pytest.raises(RuntimeError, match="SANDBOX_SNAPSHOT_UNAVAILABLE"):
        runtime._suspend_sandbox("sb-1", 1, snapshot=True)
    assert events == []
    assert "sb-1" in runtime.sandboxes


def test_shutdown_commits_and_unmounts_live_layerfs_workspaces(tmp_path: Path) -> None:
    from agent_sandbox.runtime import SandboxRuntime

    events: list[tuple[str, int]] = []
    root = tmp_path / "sb-1"
    ws = root / "workspace"
    ws.mkdir(parents=True)

    class FakeLayerfs:
        def is_mounted(self, path: Path) -> bool:
            return path == ws

        def commit(self, uid: int, message: str = "") -> None:
            events.append(("commit", uid))

        def unmount(self, uid: int) -> None:
            events.append(("unmount", uid))

        def unmount_target(self, uid: int, target: Path, *, lazy_fallback: bool = False) -> None:
            events.append(("unmount_target", uid))

    runtime = SandboxRuntime.__new__(SandboxRuntime)
    runtime.layerfs = FakeLayerfs()  # type: ignore[assignment]
    runtime._layerfs_shutdown_sandbox(LocalSandbox("sb-1", 1, 20123, root))
    assert events == [("commit", 20123), ("unmount", 20123), ("unmount_target", 20123)]


def _fake_proc(
    root: Path,
    pid: int,
    uid: int,
    argv: list[str],
    cgroup: str,
    *,
    exe: str | None = None,
) -> None:
    entry = root / str(pid)
    entry.mkdir()
    (entry / "status").write_text(f"Name:\tx\nUid:\t{uid}\t{uid}\t{uid}\t{uid}\n")
    (entry / "cmdline").write_bytes(b"\0".join(a.encode() for a in argv) + b"\0")
    (entry / "cgroup").write_text(cgroup + "\n")
    if exe is not None:
        (entry / "exe").symlink_to(exe)


def test_layerfs_services_are_told_apart_from_sandbox_processes(tmp_path: Path) -> None:
    from agent_sandbox.supervisor import is_layerfs_service, processes_by_uid

    proc = tmp_path / "proc"
    proc.mkdir()
    daemon_exe = "/opt/lfs/daemon"
    cli_exe = "/opt/lfs/cli"
    _fake_proc(
        proc,
        10,
        5000,
        ["layerfs-daemon", "--config", "x"],
        "0::/worker",
        exe=daemon_exe,
    )
    _fake_proc(
        proc,
        11,
        5000,
        ["/proc/self/exe", "worker", "--host"],
        "0::/worker",
        exe=cli_exe,
    )
    _fake_proc(
        proc,
        12,
        5000,
        ["sh", "-c", "sleep 1"],
        "0::/sandboxes/a/exec-1",
        exe="/bin/sh",
    )
    # A command that names itself like the host worker is still a sandbox process.
    _fake_proc(
        proc,
        13,
        5000,
        ["/proc/self/exe", "worker", "--host"],
        "0::/sandboxes/a/exec-1",
        exe="/usr/bin/python3",
    )
    # Without cgroups (bare 0::/), a command spoofing argv[0]=layerfs-daemon must NOT be skipped!
    _fake_proc(
        proc,
        14,
        5000,
        ["layerfs-daemon", "--fake"],
        "0::/",
        exe="/usr/bin/python3",
    )
    # Even without cgroups (bare 0::/), the real host-only daemon exe IS recognized when trusted_executables is set.
    _fake_proc(
        proc,
        15,
        5000,
        ["layerfs-daemon", "--config", "y"],
        "0::/",
        exe=daemon_exe,
    )

    # Fallback mode (no trusted_executables): requires explicit non-root worker cgroup.
    assert is_layerfs_service(10, proc) and is_layerfs_service(11, proc)
    assert not is_layerfs_service(12, proc) and not is_layerfs_service(13, proc)
    assert not is_layerfs_service(14, proc) and not is_layerfs_service(15, proc)

    # Hardened mode (trusted_executables from LayerfsBackend): verifies /proc/<pid>/exe.
    trusted = frozenset({cli_exe, daemon_exe})
    assert is_layerfs_service(10, proc, trusted_executables=trusted)
    assert is_layerfs_service(11, proc, trusted_executables=trusted)
    assert not is_layerfs_service(12, proc, trusted_executables=trusted)
    assert not is_layerfs_service(13, proc, trusted_executables=trusted)
    assert not is_layerfs_service(14, proc, trusted_executables=trusted)
    assert is_layerfs_service(15, proc, trusted_executables=trusted)

    everything = processes_by_uid(proc)
    assert sorted(everything[5000]) == [10, 11, 12, 13, 14, 15]
    filtered = processes_by_uid(
        proc, skip_layerfs_services=True, layerfs_executables=trusted
    )
    assert sorted(filtered[5000]) == [12, 13, 14]
