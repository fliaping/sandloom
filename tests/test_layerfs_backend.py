"""LayerFS workspace backend: naming, mount detection, the sandbox-UID helper and commits.

These tests need neither FUSE nor the LayerFS binary; the Docker verification in
docs/LAYERFS.md covers real mounts.
"""

from __future__ import annotations

import base64
import os
import re
from pathlib import Path

import pytest

from agent_sandbox import layerfs as layerfs_module
from agent_sandbox.layerfs import LayerfsBackend, project_name
from agent_sandbox.runtime import LocalSandbox
from agent_sandbox.uid_helper import run_as_uid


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


def test_describe_reports_store_and_sharing(tmp_path: Path) -> None:
    assert _backend(tmp_path).describe() == {
        "backend": "layerfs",
        "store": "sqlite",
        "shared_across_workers": False,
    }
    shared = LayerfsBackend(
        binary=tmp_path / "l", home_root=tmp_path, store="s", postgres_url="postgres://db/x"
    )
    assert shared.describe()["shared_across_workers"] is True
    assert shared.describe()["store"] == "postgresql"


def test_check_fails_without_the_binary(tmp_path: Path) -> None:
    with pytest.raises(layerfs_module.LayerfsError, match="SANDBOX_LAYERFS_BINARY_MISSING"):
        _backend(tmp_path).check()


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


def _fake_proc(root: Path, pid: int, uid: int, argv: list[str], cgroup: str) -> None:
    entry = root / str(pid)
    entry.mkdir()
    (entry / "status").write_text(f"Name:\tx\nUid:\t{uid}\t{uid}\t{uid}\t{uid}\n")
    (entry / "cmdline").write_bytes(b"\0".join(a.encode() for a in argv) + b"\0")
    (entry / "cgroup").write_text(cgroup + "\n")


def test_layerfs_services_are_told_apart_from_sandbox_processes(tmp_path: Path) -> None:
    from agent_sandbox.supervisor import is_layerfs_service, processes_by_uid

    proc = tmp_path / "proc"
    proc.mkdir()
    _fake_proc(
        proc,
        10,
        5000,
        ["/opt/layerfs/bundle/linux-x86_64/layerfs-daemon", "--config", "x"],
        "0::/worker",
    )
    _fake_proc(proc, 11, 5000, ["/proc/self/exe", "worker", "--host"], "0::/worker")
    _fake_proc(proc, 12, 5000, ["sh", "-c", "sleep 1"], "0::/sandboxes/a/exec-1")
    # A command that names itself like the host worker is still a sandbox process.
    _fake_proc(proc, 13, 5000, ["/proc/self/exe", "worker", "--host"], "0::/sandboxes/a/exec-1")
    assert is_layerfs_service(10, proc) and is_layerfs_service(11, proc)
    assert not is_layerfs_service(12, proc) and not is_layerfs_service(13, proc)
    everything = processes_by_uid(proc)
    assert sorted(everything[5000]) == [10, 11, 12, 13]
    filtered = processes_by_uid(proc, skip_layerfs_services=True)
    assert sorted(filtered[5000]) == [12, 13]
