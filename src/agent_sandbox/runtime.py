"""Isolated UID + cgroup v2/prlimit + Bubblewrap execution layer."""

from __future__ import annotations

import asyncio
import base64
import contextlib
import fcntl
import hashlib
import logging
import os
import shutil
import signal
import subprocess
import sys
import tempfile
import time
import uuid
from collections.abc import Iterator, Mapping, Sequence
from dataclasses import dataclass, field
from pathlib import Path, PurePosixPath
from typing import Any

import agent_sandbox_runtime
from agent_sandbox_runtime import (
    PLATFORM_PYTHON_RUNTIME,
    PLATFORM_RUNTIME_PACKAGES,
    InteractiveEnvironment,
    InteractiveSandboxCommandBuilder,
    IsolationLevel,
    SandboxMount,
    SandboxRuntimeProfile,
    Toolchain,
    build_toolchain,
    negotiate_isolation,
    toolchains_needing_procfs,
    toolchains_unavailable_at,
)
from agent_sandbox_runtime import (
    BubblewrapCommandBuilder as SharedBubblewrapCommandBuilder,
)

from .archive import ArchiveError, ArchiveLimits
from .cgroups import (
    CgroupLimits,
    CgroupManager,
    CgroupUnavailable,
    block_device_of,
    placement_prefix,
)
from .config import Settings
from .dormant import restore_snapshot, write_snapshot
from .isolation_policy import negotiate_features
from .layerfs import LayerfsBackend, LayerfsError
from .schemas import ExecRequest, ExecResponse
from .supervisor import DISK, SandboxSupervisor, can_read_foreign_io, disk_usage
from .templates import (
    TEMPLATE_MOUNT_ROOT,
    LocalTemplateCache,
    TemplateError,
    TemplateManager,
    TemplateRecord,
    template_object_store,
)
from .threading import complete_before_cancelling, complete_in_thread
from .toolchain_probe import probe_toolchains
from .uid_helper import SourceOpenError, run_as_uid
from .workspace import WorkspaceFiles, open_directory, workspace_parts

logger = logging.getLogger(__name__)

_GENERIC_RUNTIME_PROBE = """
import os
import sys

try:
    import agent_sandbox_runtime
    import sqlalchemy
except Exception as exc:
    print(f"runtime_unavailable:{type(exc).__name__}", file=sys.stderr)
    raise
"""


@dataclass(frozen=True, slots=True)
class LocalSandbox:
    sandbox_id: str
    generation: int
    uid: int
    root: Path

    @property
    def workspace(self) -> Path:
        return self.root / "workspace"


@dataclass(slots=True)
class DormantSandbox:
    """A suspended sandbox: its directory is kept, its capacity slot is not.

    Only what a resume on this worker needs. `snapshot` records whether the
    object store holds a copy, which is what makes the local directory safe to
    evict under disk pressure.
    """

    sandbox_id: str
    generation: int
    uid: int
    suspended_at: float
    snapshot: bool
    templates: tuple[TemplateRecord, ...] = ()
    evicted: bool = False


@dataclass(frozen=True, slots=True)
class RuntimeExtension:
    """Generic customization supplied by an optional execution plugin.

    Private packages may inject deployment-managed environment variables,
    read-only mounts, directory targets, and an additional startup probe while
    reusing the public Bubblewrap backend.
    """

    managed_environment: tuple[tuple[str, str], ...] = ()
    mounts: tuple[SandboxMount, ...] = ()
    directories: tuple[str, ...] = ()
    probe_script: str = ""
    capability_labels: Mapping[str, object] = field(default_factory=dict)


class BubblewrapCommandBuilder:
    """Service adapter over the reusable Bubblewrap runtime package."""

    def __init__(
        self,
        settings: Settings,
        *,
        disable_nested_userns: bool = True,
        isolation_level: IsolationLevel = IsolationLevel.BASIC,
        additional_features: tuple[str, ...] = (),
        extension: RuntimeExtension | None = None,
        rlimit_memory: bool = True,
    ) -> None:
        self.settings = settings
        self.rlimit_memory = rlimit_memory
        self.disable_nested_userns = disable_nested_userns
        self.isolation_level = isolation_level
        self.extension = extension or RuntimeExtension()
        profile = _runtime_profile(
            settings,
            disable_nested_userns=disable_nested_userns,
            isolation_level=isolation_level,
            additional_features=additional_features,
            rlimit_memory=rlimit_memory,
        )
        self.profile = profile
        self._shared = InteractiveSandboxCommandBuilder(
            profile,
            InteractiveEnvironment(
                python_index_url=settings.python_index_url,
                npm_registry=settings.npm_registry,
                no_proxy=settings.no_proxy,
                http_proxies=tuple(settings.http_proxies),
                managed_environment=self.extension.managed_environment,
                platform_python_runtime=Path(sys.prefix),
                platform_runtime_packages=_platform_runtime_packages(),
                extra_mounts=self.extension.mounts,
                extra_directories=self.extension.directories,
                toolchains=configured_toolchains(settings),
            ),
        )
        self._probe = SharedBubblewrapCommandBuilder(profile)

    def build(
        self,
        sandbox: LocalSandbox,
        request: ExecRequest,
        *,
        template_mounts: Sequence[SandboxMount] = (),
    ) -> list[str]:
        # A login shell re-reads /etc/profile, which assigns PATH outright and
        # would hide every toolchain the sandbox was given. The profile written
        # here is what the shell reads afterwards.
        self._shared.ensure_login_path(sandbox_root=sandbox.root, sandbox_uid=sandbox.uid)
        return self._shared.build(
            sandbox_root=sandbox.root,
            sandbox_uid=sandbox.uid,
            argv=request.argv,
            cwd=request.cwd,
            user_env=request.env,
            extra_mounts=template_mounts,
        )

    @property
    def toolchains(self) -> tuple[Toolchain, ...]:
        """The languages this worker gives every sandbox."""
        return self._shared.environment.resolved_toolchains()

    def probe(self) -> dict[str, object]:
        return self._probe.probe()


def _platform_runtime_packages() -> Path:
    package_file = agent_sandbox_runtime.__file__
    if package_file is None:
        raise RuntimeError("cannot locate the managed agent_sandbox_runtime package")
    return Path(package_file).resolve().parent.parent


def configured_toolchains(settings: Settings) -> tuple[Toolchain, ...]:
    """Build the toolchains this deployment enabled, in configured order.

    Every registry is passed to every builder; each one takes only the keywords
    it declares. The Python toolchain additionally receives the platform
    interpreter paths, which the service mounts read-only so a sandbox can run
    Python without one installed in its own workspace.
    """

    options = {
        "index_url": settings.python_index_url,
        "registry": settings.npm_registry,
        "proxy": settings.go_proxy,
        "sumdb": settings.go_sumdb,
        "registry_url": settings.cargo_registry_url or None,
        "maven_repository_url": settings.maven_repository_url or None,
        "java_home": settings.java_home or None,
        "jvm_max_ram_bytes": (
            settings.memory_limit_bytes
            if settings.jvm_max_ram_from_limit and settings.memory_limit_bytes
            else None
        ),
        "launcher_dir": settings.rust_launcher_dir or None,
        "platform_python_runtime": PLATFORM_PYTHON_RUNTIME,
        "platform_runtime_packages": PLATFORM_RUNTIME_PACKAGES,
    }
    return tuple(build_toolchain(name, **options) for name in settings.toolchains)


class SandboxRuntime:
    def __init__(
        self,
        settings: Settings,
        *,
        extension: RuntimeExtension | None = None,
        templates: TemplateManager | None = None,
    ) -> None:
        self.settings = settings
        self.extension = extension or RuntimeExtension()
        if settings.egress_denied_addresses or settings.egress_allowed_literals:
            raise ValueError(
                "SANDBOX_EGRESS_POLICY_UNSUPPORTED: the built-in execution backend "
                "cannot enforce address policies; use an enforcing execution plugin"
            )
        self.builder = BubblewrapCommandBuilder(settings, extension=self.extension)
        self.templates = templates or TemplateManager(
            LocalTemplateCache(
                settings.template_cache_root,
                max_total_bytes=settings.template_cache_max_bytes,
                max_extract_bytes=settings.template_max_extract_bytes,
            ),
            # The same store the catalog uses, or a template resolves everywhere
            # and its bytes live only here.
            object_store=template_object_store(settings),
            max_archive_bytes=settings.template_max_archive_bytes,
            snapshot_limits=ArchiveLimits(
                max_source_bytes=settings.template_max_extract_bytes,
                max_archive_bytes=settings.template_max_archive_bytes,
                max_entries=settings.template_snapshot_max_entries,
                max_depth=settings.template_snapshot_max_depth,
                timeout_seconds=settings.template_snapshot_timeout_seconds,
            ),
        )
        self.sandboxes: dict[str, LocalSandbox] = {}
        self.processes: dict[tuple[str, str], asyncio.subprocess.Process] = {}
        self.last_active_at: dict[str, float] = {}
        self._attached_templates: dict[str, tuple[TemplateRecord, ...]] = {}
        self._destroying: set[str] = set()
        self._destroy_tasks: dict[str, asyncio.Task[None]] = {}
        # Suspended sandboxes. Not in `sandboxes`, so they hold no capacity slot.
        self.dormant: dict[str, DormantSandbox] = {}
        self.cgroups = CgroupManager(
            CgroupLimits(
                cpu_cores=settings.cpu_quota or None,
                memory_bytes=settings.memory_limit_bytes or None,
                pids=settings.pids_limit or None,
                worker_memory_reserve_bytes=settings.worker_memory_reserve_bytes,
                io_device=settings.io_device or block_device_of(settings.workspace_root),
                io_rbps=settings.io_read_bps,
                io_wbps=settings.io_write_bps,
                io_riops=settings.io_read_iops,
                io_wiops=settings.io_write_iops,
            )
        )
        self.supervisor = SandboxSupervisor(
            memory_bytes=None,
            cpu_cores=None,
            disk_bytes=settings.disk_limit_bytes or None,
            interval=settings.supervisor_interval_seconds,
            disk_interval=settings.disk_check_interval_seconds,
            kill_uid=self._kill_uid,
        )
        self.cgroups.detail = "disabled by SANDBOX_CGROUP_MODE=off"
        self.layerfs: LayerfsBackend | None = None
        if settings.workspace_backend == "layerfs":
            self.layerfs = LayerfsBackend(
                binary=settings.layerfs_binary,
                home_root=settings.layerfs_home_root,
                store=settings.layerfs_store,
                postgres_url=settings.layerfs_postgres_url,
                postgres_user=settings.layerfs_postgres_user,
                postgres_password=settings.layerfs_postgres_password,
                setpriv_path=settings.setpriv_path,
                uid_start=settings.uid_start,
                uid_end=settings.uid_end,
            )
            self.layerfs.check()
            self.supervisor.usage_fn = self._disk_usage
            self.supervisor.skip_layerfs_services = True
            self.supervisor.layerfs_executables = self.layerfs.trusted_executables
        elif settings.workspace_backend:
            raise ValueError(
                f"SANDBOX_WORKSPACE_BACKEND must be empty or 'layerfs', not {settings.workspace_backend!r}"
            )
        self._exec_cgroups: dict[tuple[str, str], Path] = {}

    def _setup_cgroups(self) -> None:
        if self.settings.cgroup_mode == "off":
            return
        try:
            self.cgroups.setup()
        except CgroupUnavailable as exc:
            if self.settings.cgroup_mode == "required":
                raise RuntimeError(f"SANDBOX_CGROUP_UNAVAILABLE: {exc}") from exc
            logger.warning("%s; falling back to per-process rlimits", exc)

    @property
    def cgroup_active(self) -> bool:
        return self.cgroups.active

    async def probe(self) -> dict[str, object]:
        await asyncio.to_thread(self._setup_cgroups)
        rlimit_memory = not self.cgroup_active
        if not self.cgroup_active:
            # No kernel aggregate: the supervisor enforces the sandbox totals.
            self.supervisor.memory_bytes = self.settings.memory_limit_bytes or None
            self.supervisor.cpu_cores = self.settings.cpu_quota or None
            io_wanted = bool(self.settings.io_read_bps or self.settings.io_write_bps)
            self._io_accounting = io_wanted and await asyncio.to_thread(
                can_read_foreign_io, str(self.settings.setpriv_path), self.settings.uid_start
            )
            if self._io_accounting:
                self.supervisor.io_read_bps = self.settings.io_read_bps or None
                self.supervisor.io_write_bps = self.settings.io_write_bps or None
        self.supervisor.start()
        runtime_report = await asyncio.to_thread(self.builder.probe)
        probe_root = self.settings.workspace_root / f".probe-{uuid.uuid4().hex}"
        probe_id = probe_root.name
        try:
            for name in ("workspace", "home", "cache", "envs"):
                (probe_root / name).mkdir(parents=True, exist_ok=True)
            await asyncio.to_thread(
                _initialize_top_level,
                probe_root,
                self.settings.uid_start,
                ("workspace", "home", "cache", "envs"),
            )
            request = ExecRequest(
                exec_id="probe",
                generation=1,
                argv=[
                    f"{PLATFORM_PYTHON_RUNTIME}/bin/python",
                    "-c",
                    _GENERIC_RUNTIME_PROBE + self.extension.probe_script,
                ],
                timeout_seconds=10,
            )
            candidates: dict[IsolationLevel, BubblewrapCommandBuilder] = {}
            results: dict[IsolationLevel, tuple[bool, str]] = {}
            for level in reversed(tuple(IsolationLevel)):
                failures: list[str] = []
                for disable_nested_userns in (True, False):
                    candidate = BubblewrapCommandBuilder(
                        self.settings,
                        disable_nested_userns=disable_nested_userns,
                        isolation_level=level,
                        extension=self.extension,
                        rlimit_memory=rlimit_memory,
                    )
                    ok, detail = await self._probe_candidate(
                        candidate,
                        LocalSandbox("probe", 1, self.settings.uid_start, probe_root),
                        request,
                    )
                    if ok:
                        candidates[level] = candidate
                        results[level] = (True, "ok")
                        break
                    failures.append(f"disable_nested_userns={disable_nested_userns}: {detail}")
                else:
                    results[level] = (False, " | ".join(failures))
                if level.label == "strict" and results[level][0] and not self.cgroup_active:
                    # strict promises aggregate resource limits as well as a
                    # cgroup namespace; without delegation it cannot keep that.
                    results[level] = (False, f"resource limits: {self.cgroups.detail}")
                    candidates.pop(level, None)

            selection = negotiate_isolation(
                self.settings.isolation_level,
                lambda level: results[level],
            )
            self.builder = candidates[selection.selected]
            feature_candidates: dict[tuple[str, ...], BubblewrapCommandBuilder] = {(): self.builder}

            async def probe_features(features: tuple[str, ...]) -> tuple[bool, str]:
                failures = []
                for disable_nested in (True, False):
                    candidate = BubblewrapCommandBuilder(
                        self.settings,
                        isolation_level=selection.selected,
                        additional_features=features,
                        disable_nested_userns=disable_nested,
                        extension=self.extension,
                        rlimit_memory=rlimit_memory,
                    )
                    ok, detail = await self._probe_candidate(
                        candidate,
                        LocalSandbox("probe", 1, self.settings.uid_start, probe_root),
                        request,
                    )
                    if ok:
                        feature_candidates[features] = candidate
                        return True, "ok"
                    failures.append(f"disable_nested_userns={disable_nested}: {detail}")
                return False, " | ".join(failures)

            feature_selection = await negotiate_features(
                selection.selected.features,
                self.settings.isolation_required_features,
                self.settings.isolation_optional_features,
                probe_features,
            )
            self.builder = feature_candidates[feature_selection.enabled]
            actual_features = self.builder.profile.features
            effective_hash = self.builder.profile.effective_profile_hash
            object.__setattr__(self.settings, "profile_hash", effective_hash)
            sandbox = LocalSandbox(probe_id, 1, self.settings.uid_start, probe_root)
            self.sandboxes[probe_id] = sandbox

            async def launch(request: ExecRequest) -> ExecResponse:
                return await self.execute(sandbox, request)

            checks = await probe_toolchains(
                (toolchain.name for toolchain in self.builder.toolchains), launch
            )
        finally:
            self.sandboxes.pop(probe_id, None)
            self.last_active_at.pop(probe_id, None)
            await asyncio.to_thread(self.cgroups.remove_sandbox, probe_id)
            await asyncio.to_thread(shutil.rmtree, probe_root, True)
        toolchains = self.builder.toolchains
        return {
            **runtime_report,
            **selection.as_dict(),
            "features": list(actual_features),
            "profile_mode": "custom" if feature_selection.enabled else "level",
            "feature_policy": {
                "required": self.settings.isolation_required_features,
                "optional": self.settings.isolation_optional_features,
                "enabled_additions": list(feature_selection.enabled),
                "skipped_optional": feature_selection.skipped,
            },
            # Keep static hints for older clients, but report measured launch
            # results separately so a custom image can work at a lower Level.
            "toolchains": {
                "configured": [toolchain.name for toolchain in toolchains],
                "needs_procfs": list(toolchains_needing_procfs(toolchains)),
                "unavailable_at_this_level": list(
                    name
                    for name in toolchains_unavailable_at(actual_features, toolchains)
                    if checks.get(name, {}).get("status") in {"failed", "timed_out"}
                ),
                "isolation_hints": list(toolchains_unavailable_at(actual_features, toolchains)),
                "checks": checks,
                "available": [
                    name for name, check in checks.items() if check["status"] == "available"
                ],
            },
            "profile_hash": effective_hash,
            "private_tmp": True,
            "disable_nested_userns": self.builder.disable_nested_userns,
            # Verified in the target container: unprivileged OverlayFS is unavailable,
            # so the workspace always uses a plain bind mount.
            "overlay": False,
            "pid_namespace": "pid_namespace" in actual_features,
            "cgroup_namespace": "cgroup_namespace" in actual_features,
            "network_namespace": self.settings.network_mode == "isolated",
            "egress_address_filter": False,
            "resource_control": {
                "process_limits": {
                    "cpu_seconds_per_process": self.settings.cpu_seconds,
                    "processes_per_real_uid": self.settings.max_processes,
                    "open_files_per_process": self.settings.max_open_files,
                    "bytes_per_file": self.settings.max_file_size_bytes,
                },
                **self._resource_report(selection.selected.label),
            },
            "landlock": False,
            "extension": dict(self.extension.capability_labels),
        }

    def _resource_report(self, level: str) -> dict[str, object]:
        cg = self.cgroup_active
        settings = self.settings
        sup = self.supervisor
        rlimit_as = (not cg) and bool(settings.address_space_limit_bytes)
        interval_ms = int(settings.supervisor_interval_seconds * 1000)
        supervised = (
            f"supervised: /proc sampled every {interval_ms} ms; may overshoot "
            "for up to one interval and does not charge processes shorter than it"
        )

        def how(kernel: bool, supervised_on: bool) -> str | None:
            return "kernel (cgroup v2)" if kernel else supervised if supervised_on else None

        memory = how(cg and bool(settings.memory_limit_bytes), bool(sup.memory_bytes))
        cpu = how(cg and bool(settings.cpu_quota), bool(sup.cpu_cores))
        pids = (
            "kernel (cgroup v2 pids.max)"
            if cg and settings.pids_limit
            else "kernel (RLIMIT_NPROC on the sandbox's own UID)"
            if settings.max_processes
            else None
        )
        disk = (
            f"supervised: allocated blocks summed every "
            f"{settings.disk_check_interval_seconds:g} s; growth over the quota kills "
            "the running executions, File API writes are refused"
            if sup.disk_bytes
            else None
        )
        io = (
            f"kernel ({self.cgroups.io_detail})"
            if cg and self.cgroups.io_active
            else (
                "supervised: storage read/write bytes (/proc/<pid>/io) duty-cycled to "
                "the bps limits; page-cache writes are charged when written back"
            )
            if not cg and (sup.io_read_bps or sup.io_write_bps)
            else (
                "none: per-process I/O counters of sandbox UIDs are unreadable "
                "(the worker needs CAP_SYS_PTRACE); lowest I/O priority (ionice) only"
            )
            if not cg
            else f"none: {self.cgroups.io_detail}"
        )
        return {
            "scheme": "cgroup_v2" if cg else "rlimit+supervisor",
            "isolation_level": level,
            "cgroup": {**self.cgroups.report(), "mode": settings.cgroup_mode},
            "supervisor": sup.report() if not cg or sup.disk_bytes else None,
            "sandbox_cpu_quota": cpu is not None,
            "sandbox_memory_quota": memory is not None,
            "sandbox_pid_quota": pids is not None,
            "sandbox_disk_quota": disk is not None,
            "sandbox_io_limit": (cg and self.cgroups.io_active)
            or (not cg and bool(sup.io_read_bps or sup.io_write_bps)),
            "execution_cgroup_supervision": cg,
            "enforcement": {
                "cpu": cpu,
                "memory": memory,
                "pids": pids,
                "disk": disk,
                "io": io,
            },
            "limits": {
                "cpu_cores_per_sandbox": settings.cpu_quota or None,
                "memory_bytes_per_sandbox": settings.memory_limit_bytes or None,
                "swap_bytes_per_sandbox": 0 if cg and settings.memory_limit_bytes else None,
                "pids_per_sandbox": settings.pids_limit if cg else settings.max_processes,
                "disk_bytes_per_sandbox": settings.disk_limit_bytes or None,
                "io_max": self.cgroups.limits.io_line if cg else None,
                "address_space_bytes_per_process": (
                    settings.address_space_limit_bytes if rlimit_as else None
                ),
                "wall_clock_seconds_per_exec_default": settings.default_timeout_seconds,
                "worker_memory_reserve_bytes": (
                    settings.worker_memory_reserve_bytes if cg else None
                ),
            },
        }

    async def _probe_candidate(
        self,
        builder: BubblewrapCommandBuilder,
        sandbox: LocalSandbox,
        request: ExecRequest,
    ) -> tuple[bool, str]:
        command = builder.build(sandbox, request)
        process: asyncio.subprocess.Process | None = None
        try:
            process = await asyncio.create_subprocess_exec(
                *command,
                stdout=asyncio.subprocess.PIPE,
                stderr=asyncio.subprocess.PIPE,
            )
            _, stderr = await asyncio.wait_for(process.communicate(), timeout=15)
        except TimeoutError as exc:
            if process is not None and process.returncode is None:
                process.kill()
                await process.wait()
            return False, f"{type(exc).__name__}: {exc}"
        except OSError as exc:
            return False, f"{type(exc).__name__}: {exc}"
        if process.returncode == 0:
            return True, "ok"
        return False, stderr.decode(errors="replace")[-2000:].strip() or "probe failed"

    async def create(self, sandbox_id: str, generation: int, uid: int) -> LocalSandbox:
        return await complete_in_thread(self._create_sandbox, sandbox_id, generation, uid)

    def _create_sandbox(self, sandbox_id: str, generation: int, uid: int) -> LocalSandbox:
        self._check_not_destroying(sandbox_id)
        with self._template_lock(sandbox_id):
            return self._create_sandbox_locked(sandbox_id, generation, uid)

    def _create_sandbox_locked(self, sandbox_id: str, generation: int, uid: int) -> LocalSandbox:
        self._check_not_destroying(sandbox_id)
        existing = self.sandboxes.get(sandbox_id)
        if existing and existing.generation == generation and existing.uid == uid:
            self.touch(sandbox_id)
            return existing
        root = _sandbox_root(self.settings.workspace_root, sandbox_id)
        root_existed = root.exists()
        if not root_existed and not self.disk_status()["available"]:
            raise RuntimeError("SANDBOX_WORKER_DISK_PRESSURE")
        root.mkdir(parents=True, exist_ok=True)
        if root.is_symlink():
            raise RuntimeError("the sandbox root may not be a symlink")
        names = ("workspace", "home", "cache", "envs", "logs")
        if root_existed:
            _validate_top_level(
                root,
                uid,
                names,
                skip_workspace=self.layerfs is not None
                and self.layerfs.is_mounted(root / "workspace"),
            )
        else:
            for name in names:
                (root / name).mkdir(exist_ok=True)
            _initialize_top_level(root, uid, names)
        sandbox = LocalSandbox(sandbox_id=sandbox_id, generation=generation, uid=uid, root=root)
        if self.layerfs is not None:
            self.layerfs.mount(sandbox_id, uid, sandbox.workspace)
        self.sandboxes[sandbox_id] = sandbox
        self.touch(sandbox_id)
        return sandbox

    def get(self, sandbox_id: str, generation: int) -> LocalSandbox:
        sandbox = self.sandboxes.get(sandbox_id)
        if sandbox is None or sandbox.generation != generation:
            raise RuntimeError("STALE_SANDBOX_GENERATION")
        return sandbox

    async def execute(self, sandbox: LocalSandbox, request: ExecRequest) -> ExecResponse:
        self.get(sandbox.sandbox_id, sandbox.generation)
        with self._execution_lock(sandbox, request.exec_scope):
            response = await self._execute_locked(sandbox, request)
            if self.layerfs is not None and not self._has_processes(sandbox.sandbox_id):
                # Commit while still holding the execution lock so suspend or
                # destroy cannot unmount the workspace underneath the commit.
                # Scoped executions run concurrently; commit once none is left.
                await asyncio.to_thread(self._layerfs_commit, sandbox)
        return response

    @contextlib.contextmanager
    def _execution_lock(self, sandbox: LocalSandbox, exec_scope: str | None) -> Iterator[None]:
        """Lock the smallest reliable unit of work.

        A scoped execution takes a shared global lock plus an exclusive lock on
        its own scope, so different scopes run concurrently. An unscoped
        lifecycle command takes the global lock exclusively. Acquisition is
        nonblocking: conflicting work is refused rather than queued. Release
        separately drains this lock after terminating active executions.
        """
        self._check_not_destroying(sandbox.sandbox_id)
        lock_root = sandbox.root / ".exec-locks"
        lock_root.mkdir(mode=0o700, exist_ok=True)
        global_stream = (lock_root / "global.lock").open("a+b")
        scope_stream = None
        try:
            global_mode = fcntl.LOCK_SH if exec_scope else fcntl.LOCK_EX
            fcntl.flock(global_stream.fileno(), global_mode | fcntl.LOCK_NB)
            if exec_scope:
                scope_stream = (lock_root / f"scope-{exec_scope}.lock").open("a+b")
                fcntl.flock(scope_stream.fileno(), fcntl.LOCK_EX | fcntl.LOCK_NB)
            yield
        except BlockingIOError as exc:
            raise RuntimeError(
                "SANDBOX_EXEC_SCOPE_LOCKED" if exec_scope else "SANDBOX_SHARED_WORKSPACE_LOCKED"
            ) from exc
        finally:
            if scope_stream is not None:
                fcntl.flock(scope_stream.fileno(), fcntl.LOCK_UN)
                scope_stream.close()
            fcntl.flock(global_stream.fileno(), fcntl.LOCK_UN)
            global_stream.close()

    @contextlib.contextmanager
    def _path_lock(
        self, sandbox: LocalSandbox, path: str, *, shared: bool = False
    ) -> Iterator[None]:
        """Lock one target path so file calls do not serialize the whole sandbox."""
        self._check_not_destroying(sandbox.sandbox_id)
        exec_lock_root = sandbox.root / ".exec-locks"
        exec_lock_root.mkdir(mode=0o700, exist_ok=True)
        global_stream = (exec_lock_root / "global.lock").open("a+b")
        lock_root = sandbox.root / ".file-locks"
        lock_root.mkdir(mode=0o700, exist_ok=True)
        # A path can exceed filename limits and contain separators, so key the
        # lock file on a digest instead of the path itself.
        canonical = "/workspace/" + "/".join(workspace_parts(path))
        digest = hashlib.sha256(canonical.encode()).hexdigest()
        stream = (lock_root / f"path-{digest}.lock").open("a+b")
        try:
            # File calls may run in parallel, but must not bypass a lifecycle
            # command such as recovery or release that holds the global lock.
            fcntl.flock(global_stream.fileno(), fcntl.LOCK_SH | fcntl.LOCK_NB)
            fcntl.flock(
                stream.fileno(),
                (fcntl.LOCK_SH if shared else fcntl.LOCK_EX) | fcntl.LOCK_NB,
            )
            # A suspend unregisters the sandbox while it holds the global lock
            # exclusively, so a call that obtained its handle earlier finds out
            # here instead of writing into a dormant workspace.
            self._check_not_dormant(sandbox)
            yield
        except BlockingIOError as exc:
            raise RuntimeError("SANDBOX_FILE_PATH_LOCKED") from exc
        finally:
            fcntl.flock(stream.fileno(), fcntl.LOCK_UN)
            stream.close()
            fcntl.flock(global_stream.fileno(), fcntl.LOCK_UN)
            global_stream.close()

    async def _execute_locked(self, sandbox: LocalSandbox, request: ExecRequest) -> ExecResponse:
        self.touch(sandbox.sandbox_id)
        template_mounts = await asyncio.to_thread(self._resolve_templates, sandbox)
        self._check_not_destroying(sandbox.sandbox_id)
        self.get(sandbox.sandbox_id, sandbox.generation)
        command = self.builder.build(sandbox, request, template_mounts=template_mounts)
        leaf: Path | None = None
        if self.cgroup_active:
            leaf = await asyncio.to_thread(
                self.cgroups.create_execution, sandbox.sandbox_id, request.exec_id
            )
            command = placement_prefix(leaf) + command
        elif shutil.which("ionice"):
            # Best effort without io.max: the lowest best-effort priority, so a
            # sandbox's I/O yields to the worker's on schedulers that honour it.
            command = ["ionice", "-c", "2", "-n", "7", "--", *command]
        exec_key = request.exec_id
        self.supervisor.begin(sandbox.sandbox_id, sandbox.uid, sandbox.root, exec_key)
        started = time.monotonic()
        try:
            process = await asyncio.create_subprocess_exec(
                *command,
                stdout=asyncio.subprocess.PIPE,
                stderr=asyncio.subprocess.PIPE,
                start_new_session=True,
            )
        except BaseException:
            self.supervisor.end(sandbox.sandbox_id, exec_key)
            if leaf is not None:
                await asyncio.to_thread(self.cgroups.remove_execution, leaf)
            raise
        self.processes[(sandbox.sandbox_id, request.exec_id)] = process
        if leaf is not None:
            self._exec_cgroups[(sandbox.sandbox_id, request.exec_id)] = leaf
        timeout = request.timeout_seconds or self.settings.default_timeout_seconds
        status = "SUCCEEDED"
        assert process.stdout is not None and process.stderr is not None
        stdout_task = asyncio.create_task(
            _read_limited(process.stdout, self.settings.max_output_bytes)
        )
        stderr_task = asyncio.create_task(
            _read_limited(process.stderr, self.settings.max_output_bytes)
        )
        completion = asyncio.gather(process.wait(), stdout_task, stderr_task)
        try:
            # Release may have started while subprocess creation yielded.
            self._check_not_destroying(sandbox.sandbox_id)
            self.get(sandbox.sandbox_id, sandbox.generation)
            try:
                # A leader may exit while its descendants still hold output
                # pipes. The deadline covers both exit and output drainage.
                await asyncio.wait_for(asyncio.shield(completion), timeout=timeout)
            except TimeoutError:
                status = "TIMED_OUT"
                await self._terminate(process)
                try:
                    await asyncio.wait_for(
                        asyncio.shield(completion),
                        timeout=max(0.1, self.settings.terminate_grace_seconds),
                    )
                except TimeoutError:
                    # A descendant may escape the process group at basic
                    # isolation. Never let its inherited pipes hang the API.
                    stdout_task.cancel()
                    stderr_task.cancel()
                    completion.cancel()
                    await asyncio.gather(completion, return_exceptions=True)
            (stdout_b, stdout_cut), (stderr_b, stderr_cut) = await asyncio.gather(
                stdout_task, stderr_task
            )
        except BaseException:
            await self._terminate(process)
            stdout_task.cancel()
            stderr_task.cancel()
            completion.cancel()
            await asyncio.gather(completion, stdout_task, stderr_task, return_exceptions=True)
            raise
        finally:
            self.processes.pop((sandbox.sandbox_id, request.exec_id), None)
            verdict = self.supervisor.end(sandbox.sandbox_id, exec_key)
            stats: dict[str, int] = {}
            if leaf is not None:
                self._exec_cgroups.pop((sandbox.sandbox_id, request.exec_id), None)
                stats = await asyncio.to_thread(self.cgroups.execution_stats, leaf)
                # Kills any descendant that outlived the command, then removes
                # the leaf: nothing a command starts survives its execution.
                await asyncio.to_thread(self.cgroups.remove_execution, leaf)
            elif not self._has_processes(sandbox.sandbox_id):
                # Without a cgroup, a descendant that left the process group
                # (a fork bomb's survivors, a daemonized server) keeps the
                # sandbox UID's RLIMIT_NPROC budget. Nothing else of this
                # sandbox runs, so every process of its UID is such a leftover.
                await asyncio.to_thread(self._kill_uid, sandbox.uid)
        stdout = stdout_b.decode(errors="replace")
        stderr = stderr_b.decode(errors="replace")
        error_code = None
        if verdict == DISK:
            status = "FAILED"
            error_code = DISK
        elif (
            verdict is not None
            or stats.get("memory.oom_kill")
            or stats.get("memory.oom_group_kill")
        ):
            status = "OOM_KILLED"
            error_code = "SANDBOX_MEMORY_LIMIT_EXCEEDED"
        elif stats.get("pids.max"):
            # The command hit pids.max at least once: forks failed with EAGAIN.
            error_code = "SANDBOX_PIDS_LIMIT_REACHED"
        if status == "SUCCEEDED" and process.returncode != 0:
            status = "FAILED"
        self.touch(sandbox.sandbox_id)
        return ExecResponse(
            exec_id=request.exec_id,
            status=status,
            exit_code=process.returncode,
            stdout=stdout,
            stderr=stderr,
            duration_ms=int((time.monotonic() - started) * 1000),
            truncated=stdout_cut or stderr_cut,
            error_code=error_code,
        )

    def supports_templates(self) -> bool:
        return True

    def attach_templates(
        self, sandbox_id: str, records: Sequence[TemplateRecord]
    ) -> list[dict[str, Any]]:
        """Bind templates to a sandbox and materialize them now.

        Materializing at attach time rather than at first exec means a missing
        or corrupt template surfaces as a clear error on the call that asked for
        it, instead of as a confusing failure inside an unrelated command.
        """
        sandbox = self.sandboxes.get(sandbox_id)
        if sandbox is None:
            raise RuntimeError("STALE_SANDBOX_GENERATION")
        with self._template_lock(sandbox_id), self._execution_lock(sandbox, None):
            self._check_not_destroying(sandbox_id)
            self.get(sandbox_id, sandbox.generation)
            resolved = self.templates.resolve(records)
            self._attached_templates[sandbox_id] = tuple(records)
            return [{**record.as_dict(), "local_path": str(path)} for record, path in resolved]

    def pinned_templates(self) -> set[tuple[str, str]]:
        """Revisions currently bound to a sandbox, which pruning must not evict."""
        return {
            (record.name, record.digest)
            for records in self._attached_templates.values()
            for record in records
        }

    async def prune_template_cache(self) -> list[tuple[str, str]]:
        """Evict cached template revisions no sandbox is using, and report them.

        Disk is what bounds how many sandboxes a worker can host, and a cache of
        environment templates is the largest thing this project writes to it, so
        the budget in `SANDBOX_TEMPLATE_CACHE_MAX_BYTES` is only real if
        something enforces it. A revision bound to a live sandbox is pinned:
        it is bind-mounted into that sandbox's namespace, and removing the
        source of a bind mount breaks a sandbox that is still running.
        """
        evicted = await asyncio.to_thread(
            self.templates.cache.prune, pinned=self.pinned_templates()
        )
        if evicted:
            logger.info(
                "template cache pruned %d revision(s) to stay within the configured budget: %s",
                len(evicted),
                ", ".join(f"{name}@{digest}" for name, digest in evicted),
            )
        return evicted

    def _resolve_templates(self, sandbox: LocalSandbox) -> tuple[SandboxMount, ...]:
        records = self._attached_templates.get(sandbox.sandbox_id, ())
        if not records:
            return ()
        return tuple(
            SandboxMount(path, record.mount_target, "ro-bind")
            for record, path in self.templates.resolve(records)
        )

    def build_template(
        self,
        sandbox: LocalSandbox,
        *,
        name: str,
        source_path: str = "/envs",
        description: str = "",
        labels: dict[str, str] | None = None,
    ) -> TemplateRecord:
        """Snapshot part of a sandbox into a reusable template.

        This is the path that makes templates practical: set an environment up
        once interactively, then promote it, instead of having to describe it in
        a Dockerfile and rebuild an image.
        """
        with self._template_lock(sandbox.sandbox_id):
            self._check_not_destroying(sandbox.sandbox_id)
            self.get(sandbox.sandbox_id, sandbox.generation)
            with self._execution_lock(sandbox, None):
                source = _resolve_sandbox_path(sandbox, source_path)
                parts = source.relative_to(sandbox.root).parts
                if (
                    self.layerfs is not None
                    and parts
                    and parts[0] == "workspace"
                    and self.layerfs.is_mounted(sandbox.workspace)
                ):
                    return self._build_template_as_uid(
                        sandbox,
                        parts,
                        name=name,
                        description=description,
                        labels=labels,
                    )
                with contextlib.ExitStack() as stack:
                    try:
                        directory = stack.enter_context(open_directory(sandbox.root, parts))
                    except OSError as exc:
                        raise RuntimeError("SANDBOX_TEMPLATE_SOURCE_NOT_A_DIRECTORY") from exc
                    # Storage failures are not invalid-source errors. Translate
                    # only the no-follow source opening, not upload/cache I/O.
                    return self.templates.build(
                        name=name,
                        source=directory,
                        description=description,
                        source_sandbox_id=sandbox.sandbox_id,
                        labels=labels,
                        mount_target=f"{TEMPLATE_MOUNT_ROOT}/{name}",
                    )

    def _build_template_as_uid(
        self,
        sandbox: LocalSandbox,
        parts: tuple[str, ...],
        *,
        name: str,
        description: str,
        labels: dict[str, str] | None,
    ) -> TemplateRecord:
        """Package a LayerFS workspace path, which only the sandbox UID can read."""
        staging = self.templates.cache.staging_root
        staging.mkdir(parents=True, exist_ok=True)
        scratch = Path(tempfile.mkdtemp(prefix=f"uid-{name}-"[:60], dir=staging))
        try:
            if os.geteuid() == 0:
                os.chown(scratch, sandbox.uid, sandbox.uid)
            archive = scratch / "template.tar.gz"
            limits = self.templates.snapshot_limits
            try:
                self._uid_call(
                    sandbox.uid,
                    {
                        "op": "archive",
                        "root": str(sandbox.root),
                        "parts": list(parts),
                        "archive": str(archive),
                        "limits": {
                            "max_source_bytes": limits.max_source_bytes,
                            "max_archive_bytes": limits.max_archive_bytes,
                            "max_entries": limits.max_entries,
                            "max_depth": limits.max_depth,
                            "timeout_seconds": limits.timeout_seconds,
                        },
                    },
                )
            except SourceOpenError as exc:
                raise RuntimeError("SANDBOX_TEMPLATE_SOURCE_NOT_A_DIRECTORY") from exc
            except ArchiveError as exc:
                raise TemplateError(str(exc)) from exc
            # The archive was written by the sandbox UID; hand it back before
            # the manager reads and uploads it.
            if archive.is_symlink() or not archive.is_file():
                raise TemplateError("template helper did not produce a regular archive file")
            if os.geteuid() == 0:
                os.chown(archive, 0, 0, follow_symlinks=False)
            os.chmod(archive, 0o600)
            return self.templates.build(
                name=name,
                source=archive,
                description=description,
                source_sandbox_id=sandbox.sandbox_id,
                labels=labels,
                mount_target=f"{TEMPLATE_MOUNT_ROOT}/{name}",
                source_is_archive=True,
            )
        finally:
            shutil.rmtree(scratch, ignore_errors=True)

    def _check_not_dormant(self, sandbox: LocalSandbox) -> None:
        if sandbox.sandbox_id in self.dormant:
            raise RuntimeError("SANDBOX_SUSPENDED")
        current = self.sandboxes.get(sandbox.sandbox_id)
        if current is not None and current.generation != sandbox.generation:
            raise RuntimeError("STALE_SANDBOX_GENERATION")

    def _check_not_destroying(self, sandbox_id: str) -> None:
        if sandbox_id in self._destroying:
            raise RuntimeError("SANDBOX_RELEASING")

    @contextlib.contextmanager
    def _template_lock(self, sandbox_id: str, *, wait: bool = False) -> Iterator[None]:
        # Stable across root removal, and never reachable from an agent mount.
        lock_root = self.settings.template_cache_root / ".lifecycle-locks"
        lock_root.mkdir(mode=0o700, parents=True, exist_ok=True)
        key = hashlib.sha256(sandbox_id.encode()).hexdigest()
        with (lock_root / f"{key}.lock").open("a+b") as stream:
            try:
                fcntl.flock(stream.fileno(), fcntl.LOCK_EX | (0 if wait else fcntl.LOCK_NB))
                yield
            except BlockingIOError as exc:
                raise RuntimeError("SANDBOX_TEMPLATE_OPERATION_LOCKED") from exc
            finally:
                fcntl.flock(stream.fileno(), fcntl.LOCK_UN)

    async def cancel(self, sandbox_id: str, exec_id: str) -> bool:
        process = self.processes.get((sandbox_id, exec_id))
        if process is None:
            return False
        await self._terminate(process)
        leaf = self._exec_cgroups.get((sandbox_id, exec_id))
        if leaf is not None:
            await asyncio.to_thread(self.cgroups.remove_execution, leaf)
        return True

    async def destroy(self, sandbox_id: str, *, delete_files: bool = True) -> None:
        existing = self._destroy_tasks.get(sandbox_id)
        if existing is not None:
            await complete_before_cancelling(existing)
            return
        self._destroying.add(sandbox_id)
        worker = asyncio.create_task(self._destroy(sandbox_id, delete_files=delete_files))
        self._destroy_tasks[sandbox_id] = worker
        await complete_before_cancelling(worker)

    async def _destroy(self, sandbox_id: str, *, delete_files: bool) -> None:
        try:
            # Do not wait for an execution lock before terminating commands.
            for (sid, _), process in list(self.processes.items()):
                if sid == sandbox_id:
                    await self._terminate(process)
            await asyncio.to_thread(self.cgroups.remove_sandbox, sandbox_id)
            self.supervisor.forget(sandbox_id)
            sandbox = self.sandboxes.get(sandbox_id)
            if sandbox is not None and not self.cgroup_active:
                await asyncio.to_thread(self._kill_uid, sandbox.uid)
            await complete_in_thread(self._destroy_files, sandbox_id, delete_files)
        finally:
            self._destroying.discard(sandbox_id)
            self._destroy_tasks.pop(sandbox_id, None)

    def _destroy_files(self, sandbox_id: str, delete_files: bool) -> None:
        with self._template_lock(sandbox_id, wait=True):
            root = _sandbox_root(self.settings.workspace_root, sandbox_id)
            if root.exists():
                lock_root = root / ".exec-locks"
                lock_root.mkdir(mode=0o700, exist_ok=True)
                with (lock_root / "global.lock").open("a+b") as stream:
                    # Drain in-flight File API work and terminated executions.
                    fcntl.flock(stream.fileno(), fcntl.LOCK_EX)
                    self._remove_sandbox(sandbox_id, delete_files=delete_files)
            else:
                self._remove_sandbox(sandbox_id, delete_files=delete_files)

    def _remove_sandbox(self, sandbox_id: str, *, delete_files: bool) -> None:
        sandbox = self.sandboxes.pop(sandbox_id, None)
        self.last_active_at.pop(sandbox_id, None)
        dormant = self.dormant.pop(sandbox_id, None)
        # Unpin the revisions this sandbox held. Leaving them here would keep
        # every revision ever attached to this worker in the cache for as long
        # as the process lives, because pruning never evicts a pinned revision.
        self._attached_templates.pop(sandbox_id, None)
        if delete_files:
            root = (
                sandbox.root if sandbox else _sandbox_root(self.settings.workspace_root, sandbox_id)
            )
            if self.layerfs is not None:
                self._layerfs_release(sandbox_id, root, sandbox, dormant=dormant)
            if root.exists():
                trash_root = self.settings.workspace_root / ".trash"
                trash_root.mkdir(mode=0o700, parents=True, exist_ok=True)
                trash_path = trash_root / f"{sandbox_id}-{uuid.uuid4().hex}"
                try:
                    os.replace(root, trash_path)
                except OSError:
                    # Some shared filesystems do not support the atomic rename this relies
                    # on. Wait for the delete to finish there, so a rebuilt sandbox with
                    # the same id is not removed later by the background task.
                    shutil.rmtree(root, True)

    def _layerfs_detach_local(self, root: Path) -> None:
        assert self.layerfs is not None
        workspace = root / "workspace"
        if not self.layerfs.is_mounted(workspace):
            return
        try:
            uid = root.stat().st_uid
        except OSError:
            return
        if uid:
            self.layerfs.unmount_target(uid, workspace, lazy_fallback=True)

    def _layerfs_release(
        self,
        sandbox_id: str,
        root: Path,
        sandbox: LocalSandbox | None,
        *,
        dormant: DormantSandbox | None = None,
    ) -> None:
        """Unmount the workspace and delete its LayerFS project."""
        assert self.layerfs is not None
        uid = sandbox.uid if sandbox is not None else None
        if uid is None and dormant is not None:
            uid = dormant.uid
        if uid is None:
            try:
                uid = root.stat().st_uid
            except OSError:
                return
        if not uid:
            return
        workspace = root / "workspace"
        try:
            if root.exists() and self.layerfs.is_mounted(workspace):
                self.layerfs.unmount(uid)
                self.layerfs.unmount_target(uid, workspace, lazy_fallback=True)
            self.layerfs.delete_project(sandbox_id, uid)
        except LayerfsError:
            logger.warning("could not delete the LayerFS project of %s", sandbox_id, exc_info=True)

    def delete_shared_layerfs_project(self, sandbox_id: str, uid: int) -> None:
        """Delete a sandbox's project from a shared LayerFS Store (e.g. dead worker)."""
        if self.layerfs is None or not self.layerfs.shared or not uid:
            return
        try:
            self.layerfs.delete_project(sandbox_id, uid)
        except LayerfsError:
            logger.warning(
                "could not delete shared LayerFS project of %s", sandbox_id, exc_info=True
            )

    # ── suspend and resume ──
    #
    # A suspended sandbox keeps its directory and gives up its slot: it leaves
    # `sandboxes`, which is what the heartbeat counts as running sessions. No
    # process is frozen; suspend refuses while anything is running.

    async def suspend(
        self, sandbox_id: str, generation: int, *, snapshot: bool = False
    ) -> dict[str, object]:
        """Release the capacity slot of an idle sandbox, keeping its files.

        Idempotent: suspending a sandbox that is already dormant at this
        generation reports success and changes nothing.
        """
        return await complete_in_thread(self._suspend_sandbox, sandbox_id, generation, snapshot)

    def _suspend_sandbox(
        self, sandbox_id: str, generation: int, snapshot: bool
    ) -> dict[str, object]:
        self._check_not_destroying(sandbox_id)
        with self._template_lock(sandbox_id):
            self._check_not_destroying(sandbox_id)
            sandbox = self.sandboxes.get(sandbox_id)
            if sandbox is None:
                dormant = self.dormant.get(sandbox_id)
                if dormant is not None and dormant.generation == generation:
                    return {"status": "SUSPENDED", "snapshot": dormant.snapshot}
                raise RuntimeError("STALE_SANDBOX_GENERATION")
            if sandbox.generation != generation:
                raise RuntimeError("STALE_SANDBOX_GENERATION")
            if self._has_processes(sandbox_id):
                raise RuntimeError("SANDBOX_SUSPEND_BUSY")
            try:
                with self._execution_lock(sandbox, None):
                    # Exclusive and nonblocking: any command or file call still
                    # inside this sandbox makes the suspend fail cleanly, and
                    # none can start until the sandbox is unregistered below.
                    if self._has_processes(sandbox_id):
                        raise RuntimeError("SANDBOX_SUSPEND_BUSY")
                    store = self.templates.object_store
                    if snapshot and store is None:
                        raise RuntimeError("SANDBOX_SNAPSHOT_UNAVAILABLE")
                    if self.layerfs is not None:
                        # Commit before snapshotting, and unmount only after
                        # write_snapshot succeeds: if the snapshot fails, the
                        # route aborts back to READY with /workspace still mounted.
                        self.layerfs.commit(sandbox.uid, "sandloom suspend")
                    if snapshot:
                        assert store is not None
                        write_snapshot(
                            store,
                            sandbox_id=sandbox_id,
                            generation=generation,
                            root=sandbox.root,
                            staging_root=self._staging_root(),
                            limits=self.templates.snapshot_limits,
                            **(
                                {"parts_to_archive": ("home", "envs")}
                                if self.layerfs is not None
                                else {}
                            ),
                        )
                    if self.layerfs is not None:
                        self.layerfs.unmount(sandbox.uid)
                        self.layerfs.unmount_target(
                            sandbox.uid, sandbox.workspace, lazy_fallback=True
                        )
                    self.sandboxes.pop(sandbox_id, None)
                    self.last_active_at.pop(sandbox_id, None)
                    # A dormant sandbox runs nothing and holds no cgroup.
                    self.cgroups.remove_sandbox(sandbox_id)
                    self.supervisor.forget(sandbox_id)
                    self.dormant[sandbox_id] = DormantSandbox(
                        sandbox_id=sandbox_id,
                        generation=generation,
                        uid=sandbox.uid,
                        suspended_at=time.time(),
                        snapshot=snapshot,
                        # Kept, but not pinned: a dormant sandbox has nothing
                        # mounted, and a resume materializes them again.
                        templates=self._attached_templates.pop(sandbox_id, ()),
                    )
            except RuntimeError as exc:
                if str(exc) in {"SANDBOX_SHARED_WORKSPACE_LOCKED", "SANDBOX_EXEC_SCOPE_LOCKED"}:
                    raise RuntimeError("SANDBOX_SUSPEND_BUSY") from exc
                raise
        return {"status": "SUSPENDED", "snapshot": snapshot}

    async def resume(
        self, sandbox_id: str, generation: int, uid: int, *, restore: str = "reuse"
    ) -> tuple[LocalSandbox, str]:
        """Register a dormant sandbox again and return it with where its files came from.

        `restore="reuse"` keeps the local directory and falls back to the
        snapshot only when the directory is gone; `restore="snapshot"` replaces
        whatever is local with the snapshot, which is what a sandbox moving to a
        different worker needs. Idempotent for an already registered sandbox.
        """
        if restore not in {"reuse", "snapshot", "layerfs"}:
            raise ValueError("restore must be 'reuse', 'snapshot' or 'layerfs'")
        return await complete_in_thread(self._resume_sandbox, sandbox_id, generation, uid, restore)

    def _resume_sandbox(
        self, sandbox_id: str, generation: int, uid: int, restore: str
    ) -> tuple[LocalSandbox, str]:
        self._check_not_destroying(sandbox_id)
        with self._template_lock(sandbox_id):
            self._check_not_destroying(sandbox_id)
            existing = self.sandboxes.get(sandbox_id)
            if existing and existing.generation == generation and existing.uid == uid:
                self.touch(sandbox_id)
                return existing, "active"
            root = _sandbox_root(self.settings.workspace_root, sandbox_id)
            source = "reused"
            if self.layerfs is not None and (
                restore in {"snapshot", "layerfs"} or not root.exists()
            ):
                # Another worker, or this one without the directory: /workspace
                # comes from the LayerFS Store when the sandbox is mounted
                # below. /home and /envs come from the object-store snapshot
                # when there is one, otherwise they start empty.
                self._restore_layerfs_locked(sandbox_id, uid, root, restore)
                source = "restored"
            elif restore == "snapshot" or not root.exists():
                self._restore_locked(sandbox_id, uid, root)
                source = "restored"
            dormant = self.dormant.pop(sandbox_id, None)
            self.sandboxes.pop(sandbox_id, None)
            sandbox = self._create_sandbox_locked(sandbox_id, generation, uid)
            if dormant is not None and dormant.templates:
                self._attached_templates[sandbox_id] = dormant.templates
            return sandbox, source

    def _restore_locked(self, sandbox_id: str, uid: int, root: Path) -> None:
        store = self.templates.object_store
        if store is None:
            raise RuntimeError("SANDBOX_WORKSPACE_LOST")
        if not self.disk_status()["available"]:
            raise RuntimeError("SANDBOX_WORKER_DISK_PRESSURE")
        staging = self._staging_root() / f"restore-{uuid.uuid4().hex}"
        try:
            manifest = restore_snapshot(
                store,
                sandbox_id=sandbox_id,
                destination=staging,
                uid=uid,
                max_extract_bytes=self.settings.template_max_extract_bytes,
            )
            if manifest is None:
                raise RuntimeError("SANDBOX_WORKSPACE_LOST")
            if root.exists():
                # A stale local copy loses to the snapshot it predates.
                self._move_to_trash(sandbox_id, root)
            os.replace(staging, root)
        finally:
            shutil.rmtree(staging, ignore_errors=True)

    def _restore_layerfs_locked(self, sandbox_id: str, uid: int, root: Path, restore: str) -> None:
        store = self.templates.object_store
        if (
            root.exists()
            and self.layerfs is not None
            and self.layerfs.is_mounted(root / "workspace")
        ):
            self.layerfs.unmount_target(uid, root / "workspace", lazy_fallback=True)
        if store is not None and restore == "snapshot":
            try:
                self._restore_locked(sandbox_id, uid, root)
                return
            except RuntimeError as exc:
                if str(exc) != "SANDBOX_WORKSPACE_LOST":
                    raise
        if not self.disk_status()["available"]:
            raise RuntimeError("SANDBOX_WORKER_DISK_PRESSURE")
        if root.exists():
            self._move_to_trash(sandbox_id, root)
        root.mkdir(mode=0o700, parents=True)
        names = ("workspace", "home", "cache", "envs", "logs")
        for name in names:
            (root / name).mkdir(exist_ok=True)
        _initialize_top_level(root, uid, names)

    def _staging_root(self) -> Path:
        # Beside the sandboxes, so the final rename stays on one filesystem, and
        # under a reserved name no sandbox id can take.
        path = self.settings.workspace_root / ".staging"
        path.mkdir(mode=0o700, parents=True, exist_ok=True)
        return path

    def _move_to_trash(self, sandbox_id: str, root: Path) -> Path | None:
        trash_root = self.settings.workspace_root / ".trash"
        trash_root.mkdir(mode=0o700, parents=True, exist_ok=True)
        target = trash_root / f"{sandbox_id}-{uuid.uuid4().hex}"
        try:
            os.replace(root, target)
        except OSError:
            shutil.rmtree(root, True)
            return None
        return target

    # ── orphaned workspace directories ──
    #
    # A sandbox that resumed on another worker from its snapshot, or that was
    # released while this worker was down, leaves its directory here. Only the
    # control plane can tell that from the metadata store, so it passes in the
    # ids it found orphaned; this side keeps the clock and does the deletion.
    # The clock is a marker file per directory, created the first time the
    # directory is reported orphaned, so a restarted worker keeps counting
    # instead of starting over, and a directory that becomes owned again (or
    # disappears) loses its marker.

    def _orphan_marker_root(self) -> Path:
        # Beside the lifecycle locks, outside every sandbox mount, and skipped
        # by the template cache because of the leading dot.
        return self.settings.template_cache_root / ".orphan-workspaces"

    def _owned_here(self, sandbox_id: str) -> bool:
        # Only what runs here, or is being released here, is protected by
        # memory. A dormant entry is not: whether a sandbox is still suspended
        # on this worker is the route's to say, and a route released while this
        # worker was unreachable leaves a dormant entry behind that nothing
        # else clears. The control plane never reports a sandbox whose route
        # still names this worker, so a sandbox suspended here is never
        # reported orphaned.
        return sandbox_id in self.sandboxes or sandbox_id in self._destroying

    async def local_workspace_ids(self) -> list[str]:
        """Directories under the workspace root that no live sandbox holds."""
        return await asyncio.to_thread(self._local_workspace_ids)

    def _local_workspace_ids(self) -> list[str]:
        root = self.settings.workspace_root
        if not root.is_dir():
            return []
        found: list[str] = []
        with os.scandir(root) as entries:
            for entry in entries:
                if entry.name in _RESERVED_ROOT_NAMES or entry.name.startswith("."):
                    continue
                if not entry.is_dir(follow_symlinks=False):
                    continue
                if self._owned_here(entry.name):
                    continue
                found.append(entry.name)
        return sorted(found)

    async def reclaim_orphan_workspaces(
        self, orphaned: list[str], *, ttl_seconds: int
    ) -> list[str]:
        """Delete the directories that have been orphaned for at least `ttl_seconds`.

        `orphaned` is the full set the control plane found this cycle: a marker
        for any id not in it is dropped, so ownership coming back resets the
        clock. Returns the ids whose directory was deleted.
        """
        return await asyncio.to_thread(
            self._reclaim_orphan_workspaces, set(orphaned), ttl_seconds, time.time()
        )

    def _reclaim_orphan_workspaces(
        self, orphaned: set[str], ttl_seconds: int, now: float
    ) -> list[str]:
        markers = self._orphan_marker_root()
        markers.mkdir(mode=0o700, parents=True, exist_ok=True)
        for marker in list(markers.iterdir()):
            if marker.name not in orphaned:
                marker.unlink(missing_ok=True)
        removed: list[str] = []
        for sandbox_id in sorted(orphaned):
            try:
                root = _sandbox_root(self.settings.workspace_root, sandbox_id)
            except ValueError:
                continue
            marker = markers / sandbox_id
            if root.is_symlink() or not root.is_dir() or self._owned_here(sandbox_id):
                marker.unlink(missing_ok=True)
                continue
            try:
                first_seen = marker.stat().st_mtime
            except FileNotFoundError:
                marker.touch(mode=0o600)
                continue
            if now - first_seen < ttl_seconds:
                continue
            try:
                with self._template_lock(sandbox_id):
                    # Re-checked under the lock every create, resume and
                    # release takes: a sandbox that came back here meanwhile
                    # keeps its directory.
                    if self._owned_here(sandbox_id):
                        marker.unlink(missing_ok=True)
                        continue
                    # A dormant entry for a route released or moved elsewhere
                    # is stale; it goes with the directory.
                    self.dormant.pop(sandbox_id, None)
                    self._attached_templates.pop(sandbox_id, None)
                    if self.layerfs is not None and root.exists():
                        # A mount left by a sandbox that moved or was released
                        # while this worker was away. Only the local mount goes;
                        # the project stays in the Store for its owner.
                        self._layerfs_detach_local(root)
                    if root.exists() and (trashed := self._move_to_trash(sandbox_id, root)):
                        shutil.rmtree(trashed, True)
                    marker.unlink(missing_ok=True)
                    removed.append(sandbox_id)
            except RuntimeError:
                # Busy: a create, resume or release holds the lock. Next cycle.
                continue
        return removed

    def _kill_uid(self, uid: int) -> None:
        """SIGKILL every process of a sandbox UID, as that UID.

        kill(-1) from the UID itself reaches exactly its own processes, which
        no PID scan can do race-free against a process that keeps forking.
        """
        if os.geteuid() != 0 or uid == os.geteuid():
            return
        if self.layerfs is not None:
            # kill(-1) would also kill the LayerFS daemon and host worker that
            # serve this UID's mount. Signal the sandbox's own processes one by
            # one instead, and repeat so that processes forked meanwhile go too.
            self._kill_uid_except_layerfs(uid)
            return
        for _ in range(3):
            with contextlib.suppress(OSError, subprocess.SubprocessError):
                subprocess.run(
                    [
                        str(self.settings.setpriv_path),
                        "--reuid",
                        str(uid),
                        "--regid",
                        str(uid),
                        "--clear-groups",
                        "--",
                        "/bin/kill",
                        "-KILL",
                        "-1",
                    ],
                    stdin=subprocess.DEVNULL,
                    stdout=subprocess.DEVNULL,
                    stderr=subprocess.DEVNULL,
                    timeout=10,
                    check=False,
                )

    def _kill_uid_except_layerfs(self, uid: int) -> None:
        from .supervisor import processes_by_uid as _processes_by_uid

        executables = self.supervisor.layerfs_executables
        for _ in range(3):
            targets = _processes_by_uid(
                skip_layerfs_services=True,
                layerfs_executables=executables,
            ).get(uid, [])
            if not targets:
                return
            for pid in targets:
                with contextlib.suppress(OSError):
                    os.kill(pid, signal.SIGSTOP)
            for pid in targets:
                with contextlib.suppress(OSError):
                    os.kill(pid, signal.SIGKILL)

    def _has_processes(self, sandbox_id: str) -> bool:
        return any(sid == sandbox_id for sid, _ in self.processes) or bool(
            self.cgroups.sandbox_processes(sandbox_id)
        )

    async def reclaim_dormant_disk(self) -> list[str]:
        """Evict local copies of snapshotted dormant sandboxes under disk pressure.

        Oldest first, and only while the disk is over its watermark. A sandbox
        with no snapshot is never evicted here: its directory is the only copy,
        and only retention expiry (a release) may delete it. An evicted sandbox
        stays suspended; its resume restores from the snapshot.
        """
        evicted: list[str] = []
        if self.disk_status()["available"]:
            return evicted
        candidates = sorted(
            (item for item in self.dormant.values() if item.snapshot and not item.evicted),
            key=lambda item: item.suspended_at,
        )
        for item in candidates:
            if await asyncio.to_thread(self._evict_dormant, item.sandbox_id):
                evicted.append(item.sandbox_id)
                logger.info("evicted dormant workspace under disk pressure: %s", item.sandbox_id)
            if self.disk_status()["available"]:
                break
        return evicted

    async def adopt_dormant(
        self,
        sandbox_id: str,
        *,
        generation: int,
        uid: int,
        suspended_at: float,
        snapshot: bool,
    ) -> bool:
        """Remember a dormant directory this process has forgotten, so disk pressure can evict it.

        A restart empties `dormant`, and the directories it described stay on
        disk. The control plane knows which suspended routes still name this
        worker and whether their snapshot exists; this takes that back. It
        changes no file. Returns whether the sandbox is newly remembered.
        """
        return await asyncio.to_thread(
            self._adopt_dormant, sandbox_id, generation, uid, suspended_at, snapshot
        )

    def _adopt_dormant(
        self, sandbox_id: str, generation: int, uid: int, suspended_at: float, snapshot: bool
    ) -> bool:
        try:
            root = _sandbox_root(self.settings.workspace_root, sandbox_id)
            with self._template_lock(sandbox_id):
                if (
                    sandbox_id in self.sandboxes
                    or sandbox_id in self.dormant
                    or sandbox_id in self._destroying
                    or root.is_symlink()
                    or not root.is_dir()
                ):
                    return False
                self.dormant[sandbox_id] = DormantSandbox(
                    sandbox_id=sandbox_id,
                    generation=generation,
                    uid=uid,
                    suspended_at=suspended_at,
                    snapshot=snapshot,
                )
                return True
        except (RuntimeError, ValueError):
            # A create, resume or release holds the lock, or the id is not a
            # directory name: leave it to the next cycle.
            return False

    def _evict_dormant(self, sandbox_id: str) -> bool:
        try:
            with self._template_lock(sandbox_id):
                item = self.dormant.get(sandbox_id)
                if item is None or not item.snapshot or sandbox_id in self.sandboxes:
                    return False
                root = _sandbox_root(self.settings.workspace_root, sandbox_id)
                if self.layerfs is not None and root.exists():
                    self._layerfs_detach_local(root)
                if root.exists() and (trashed := self._move_to_trash(sandbox_id, root)):
                    # Removed now rather than by the next sweep: the point is
                    # to free the disk this cycle.
                    shutil.rmtree(trashed, True)
                item.evicted = True
                return True
        except RuntimeError:
            # A resume or release holds the lock; it decides this sandbox.
            return False

    async def shutdown(self) -> None:
        for process in list(self.processes.values()):
            await self._terminate(process)
        self.processes.clear()
        for sandbox_id, sandbox in list(self.sandboxes.items()):
            await asyncio.to_thread(self.cgroups.remove_sandbox, sandbox_id)
            if self.layerfs is not None:
                await asyncio.to_thread(self._layerfs_shutdown_sandbox, sandbox)
        self.cgroups.close()
        self.supervisor.stop()

    def _layerfs_shutdown_sandbox(self, sandbox: LocalSandbox) -> None:
        assert self.layerfs is not None
        if not self.layerfs.is_mounted(sandbox.workspace):
            return
        try:
            self.layerfs.commit(sandbox.uid, "sandloom shutdown")
        except LayerfsError:
            logger.warning(
                "could not commit LayerFS workspace on shutdown: %s",
                sandbox.sandbox_id,
                exc_info=True,
            )
        try:
            self.layerfs.unmount(sandbox.uid)
            self.layerfs.unmount_target(sandbox.uid, sandbox.workspace, lazy_fallback=True)
        except LayerfsError:
            logger.warning(
                "could not unmount LayerFS workspace on shutdown: %s",
                sandbox.sandbox_id,
                exc_info=True,
            )

    # ── LayerFS workspace helpers ──

    def _uid_call(self, uid: int, request: dict[str, Any]) -> Any:
        return run_as_uid(self.settings.setpriv_path, uid, {**request, "uid": uid})

    def _disk_usage(self, root: Path) -> int:
        """Allocated bytes of a sandbox root, counting a LayerFS mount as its UID."""
        if self.layerfs is None:
            return disk_usage(root)
        workspace = root / "workspace"
        if not self.layerfs.is_mounted(workspace):
            return disk_usage(root)
        total = 0
        try:
            names = os.listdir(root)
        except OSError:
            return 0
        for name in names:
            if name != "workspace":
                total += disk_usage(root / name)
        try:
            uid = root.stat().st_uid
            total += int(self._uid_call(uid, {"op": "disk_usage", "root": str(workspace)}))
        except (OSError, RuntimeError, ValueError):
            logger.warning("could not measure a LayerFS workspace: %s", workspace)
        return total

    def _layerfs_commit(self, sandbox: LocalSandbox) -> None:
        # Startup toolchain probes and any sandbox created outside LayerFS have
        # an ordinary directory as /workspace; there is nothing to commit.
        if self.layerfs is not None and self.layerfs.is_mounted(sandbox.workspace):
            self.layerfs.commit(sandbox.uid)

    def _files_call(self, sandbox: LocalSandbox, op: str, **kwargs: Any) -> Any:
        return self._uid_call(
            sandbox.uid, {"op": op, "workspace": str(sandbox.workspace), **kwargs}
        )

    async def write_file(self, sandbox: LocalSandbox, path: str, content_base64: str) -> None:
        content = base64.b64decode(content_base64, validate=True)
        if len(content) > self.settings.max_file_api_bytes:
            raise ValueError("file exceeds the sandbox File API size limit")
        limit = self.settings.disk_limit_bytes
        if limit and await asyncio.to_thread(self._disk_usage, sandbox.root) + len(content) > limit:
            raise RuntimeError("SANDBOX_DISK_QUOTA_EXCEEDED")
        with self._path_lock(sandbox, path):
            if self.layerfs is not None:
                await asyncio.to_thread(
                    self._files_call, sandbox, "write", path=path, content=content_base64
                )
                await asyncio.to_thread(self._layerfs_commit, sandbox)
            else:
                WorkspaceFiles(sandbox.workspace, sandbox.uid).write(path, content)
        self.touch(sandbox.sandbox_id)

    async def read_file(self, sandbox: LocalSandbox, path: str) -> str:
        with self._path_lock(sandbox, path, shared=True):
            if self.layerfs is not None:
                content = str(
                    await asyncio.to_thread(
                        self._files_call,
                        sandbox,
                        "read",
                        path=path,
                        limit=self.settings.max_file_api_bytes,
                    )
                )
            else:
                data = WorkspaceFiles(sandbox.workspace, sandbox.uid).read(
                    path, self.settings.max_file_api_bytes
                )
                content = base64.b64encode(data).decode()
        self.touch(sandbox.sandbox_id)
        return content

    async def list_directory(
        self, sandbox: LocalSandbox, path: str, *, limit: int, offset: int
    ) -> tuple[list[dict[str, Any]], int, bool]:
        """List one directory, without following symlinks out of the workspace.

        Entries are described with `lstat`, so a symlink is reported as a
        symlink rather than silently taking on the identity of whatever it
        points at. Sorting is stable and applied before paging, or a caller
        walking pages would see entries shift between requests.
        """
        with self._path_lock(sandbox, path, shared=True):
            if self.layerfs is not None:
                listed = await asyncio.to_thread(
                    self._files_call, sandbox, "list", path=path, limit=limit, offset=offset
                )
                entries, total, has_more = listed["entries"], listed["total"], listed["has_more"]
            else:
                entries, total, has_more = WorkspaceFiles(sandbox.workspace, sandbox.uid).list(
                    path, limit=limit, offset=offset
                )
        self.touch(sandbox.sandbox_id)
        return entries, total, has_more

    async def make_directory(self, sandbox: LocalSandbox, path: str, *, parents: bool) -> None:
        with self._path_lock(sandbox, path):
            if self.layerfs is not None:
                await asyncio.to_thread(
                    self._files_call, sandbox, "mkdir", path=path, parents=parents
                )
                await asyncio.to_thread(self._layerfs_commit, sandbox)
            else:
                WorkspaceFiles(sandbox.workspace, sandbox.uid).mkdir(path, parents=parents)
        self.touch(sandbox.sandbox_id)

    async def delete_path(self, sandbox: LocalSandbox, path: str, *, recursive: bool) -> None:
        """Delete a file, symlink, or directory inside the workspace.

        A symlink is unlinked rather than followed, so deleting a link that
        points outside the workspace removes the link and leaves the target
        alone.
        """
        with self._path_lock(sandbox, path):
            if self.layerfs is not None:
                await asyncio.to_thread(
                    self._files_call, sandbox, "delete", path=path, recursive=recursive
                )
                await asyncio.to_thread(self._layerfs_commit, sandbox)
            else:
                WorkspaceFiles(sandbox.workspace, sandbox.uid).delete(path, recursive=recursive)
        self.touch(sandbox.sandbox_id)

    async def move_path(
        self, sandbox: LocalSandbox, source: str, destination: str, *, overwrite: bool
    ) -> None:
        """Move or rename within the workspace.

        Both parents are pinned with no-follow directory descriptors; a final
        symlink is moved as an entry, never followed.
        """
        if workspace_parts(source) == workspace_parts(destination):
            if not workspace_parts(source):
                raise ValueError("cannot move the workspace root")
            return
        # Lock both ends in a stable order so two concurrent moves that cross
        # over each other cannot deadlock.
        first, second = sorted(
            "/workspace/" + "/".join(workspace_parts(path)) for path in (source, destination)
        )
        with self._path_lock(sandbox, first), self._path_lock(sandbox, second):
            if self.layerfs is not None:
                await asyncio.to_thread(
                    self._files_call,
                    sandbox,
                    "move",
                    source=source,
                    destination=destination,
                    overwrite=overwrite,
                )
                await asyncio.to_thread(self._layerfs_commit, sandbox)
            else:
                WorkspaceFiles(sandbox.workspace, sandbox.uid).move(
                    source, destination, overwrite=overwrite
                )
        self.touch(sandbox.sandbox_id)

    def touch(self, sandbox_id: str) -> None:
        self.last_active_at[sandbox_id] = time.monotonic()

    def idle_sandboxes(self) -> list[LocalSandbox]:
        cutoff = time.monotonic() - self.settings.idle_ttl_seconds
        active_ids = {sandbox_id for sandbox_id, _ in self.processes}
        return [
            sandbox
            for sandbox_id, sandbox in self.sandboxes.items()
            if sandbox_id not in active_ids and self.last_active_at.get(sandbox_id, 0) <= cutoff
        ]

    def disk_status(self) -> dict[str, int | bool]:
        root = self.settings.workspace_root
        probe_path = root if root.exists() else root.parent
        usage = shutil.disk_usage(probe_path)
        used_percent = int((usage.used * 100) / max(usage.total, 1))
        available = (
            usage.free >= self.settings.min_free_bytes
            and used_percent < self.settings.disk_high_watermark_percent
        )
        return {
            "available": available,
            "total_bytes": usage.total,
            "used_bytes": usage.used,
            "free_bytes": usage.free,
            "used_percent": used_percent,
        }

    async def cleanup_trash(self) -> None:
        trash_root = self.settings.workspace_root / ".trash"
        if not trash_root.exists():
            return
        for path in list(trash_root.iterdir()):
            if path.is_dir() and not path.is_symlink():
                await asyncio.to_thread(shutil.rmtree, path, True)
            else:
                await asyncio.to_thread(path.unlink, missing_ok=True)

    async def _terminate(self, process: asyncio.subprocess.Process) -> None:
        try:
            os.killpg(process.pid, signal.SIGTERM)
        except ProcessLookupError:
            return
        except PermissionError:
            if process.returncode is None:
                raise
            # Some POSIX hosts report EPERM for an orphaned zombie group.
            logger.warning("cannot signal process group of exited command %s", process.pid)
            return
        try:
            await asyncio.wait_for(
                process.wait(), timeout=max(0.1, self.settings.terminate_grace_seconds)
            )
        except TimeoutError:
            pass
        finally:
            # Always target remaining group members, even if the leader has
            # exited or a child ignored TERM. returncode describes only the leader.
            try:
                os.killpg(process.pid, signal.SIGKILL)
            except ProcessLookupError:
                pass
            except PermissionError:
                if process.returncode is None:
                    raise
                logger.warning("cannot kill process group of exited command %s", process.pid)
        with contextlib.suppress(TimeoutError):
            await asyncio.wait_for(
                process.wait(), timeout=max(0.1, self.settings.terminate_grace_seconds)
            )


def _initialize_top_level(root: Path, uid: int, names: tuple[str, ...]) -> None:
    for path in (root, *(root / name for name in names)):
        if path.is_symlink() or not path.is_dir():
            raise RuntimeError(f"illegal sandbox top-level directory: {path}")
        os.chown(path, uid, uid, follow_symlinks=False)
        os.chmod(path, 0o700)


def _validate_top_level(
    root: Path, uid: int, names: tuple[str, ...], *, skip_workspace: bool = False
) -> None:
    for path in (root, *(root / name for name in names)):
        if skip_workspace and path == root / "workspace":
            # A live LayerFS mount owned by the sandbox UID: root cannot stat it,
            # and the mount itself is the validation.
            continue
        if path.is_symlink() or not path.is_dir():
            raise RuntimeError(f"sandbox top-level directory is illegal or missing: {path}")
        if path.stat(follow_symlinks=False).st_uid != uid:
            raise RuntimeError(f"sandbox top-level directory has a mismatched UID: {path}")
        os.chmod(path, 0o700)


def _runtime_profile(
    settings: Settings,
    *,
    disable_nested_userns: bool,
    isolation_level: IsolationLevel = IsolationLevel.BASIC,
    additional_features: tuple[str, ...] = (),
    rlimit_memory: bool = True,
) -> SandboxRuntimeProfile:
    return SandboxRuntimeProfile(
        profile_id=settings.profile_id,
        profile_hash=settings.profile_hash,
        bubblewrap_path=settings.bubblewrap_path,
        setpriv_path=settings.setpriv_path,
        prlimit_path=settings.prlimit_path,
        minimum_version=settings.bubblewrap_min_version,
        disable_nested_userns=disable_nested_userns,
        isolation_level=isolation_level,
        additional_features=additional_features,
        network_isolated=settings.network_mode == "isolated",
        tmpfs_bytes=settings.tmpfs_bytes,
        cpu_seconds=settings.cpu_seconds,
        max_processes=settings.max_processes,
        max_open_files=settings.max_open_files,
        max_file_size_bytes=settings.max_file_size_bytes,
        max_address_space_bytes=(
            settings.address_space_limit_bytes or None if rlimit_memory else None
        ),
        readonly_mounts=tuple(settings.readonly_mounts),
    )


def _workspace_path(workspace: Path, virtual_path: str) -> Path:
    parts = PurePosixPath(virtual_path).parts
    if ".." in parts:
        raise ValueError("file path may not contain ..")
    # Strip the mount prefix with and without its trailing slash. Matching only
    # `/workspace/` would leave a bare `/workspace` to be treated as the
    # relative path `workspace`, resolving to `<workspace>/workspace`.
    normalized = virtual_path.rstrip("/") or "/workspace"
    if normalized == "/workspace":
        relative = ""
    else:
        relative = normalized.removeprefix("/workspace/").lstrip("/")
    target = (workspace / relative).resolve(strict=False)
    root = workspace.resolve(strict=True)
    if root not in {target, *target.parents}:
        raise ValueError("file path escapes the workspace")
    return target


# In-sandbox paths that may be snapshotted into a template. `/envs` is the
# point of the feature; `/workspace` lets a project vendor its own tree. `/home`
# and `/cache` are excluded because they hold credentials and throwaway state.
_TEMPLATE_SOURCE_ROOTS = {"/envs": "envs", "/workspace": "workspace"}


def _resolve_sandbox_path(sandbox: LocalSandbox, virtual_path: str) -> Path:
    """Lexical mapping only; callers must open every component without following links."""
    normalized = "/" + virtual_path.strip().strip("/")
    parts = PurePosixPath(normalized).parts
    if ".." in parts or "\x00" in normalized:
        raise ValueError("template source path may not contain .. or NUL")
    for mount, directory in _TEMPLATE_SOURCE_ROOTS.items():
        if normalized == mount or normalized.startswith(f"{mount}/"):
            base = sandbox.root / directory
            relative = normalized.removeprefix(mount).lstrip("/")
            return base / relative
    allowed = ", ".join(sorted(_TEMPLATE_SOURCE_ROOTS))
    raise ValueError(f"template source path must live under {allowed}")


_RESERVED_ROOT_NAMES = frozenset({".trash", ".staging"})


def _sandbox_root(workspace_root: Path, sandbox_id: str) -> Path:
    if sandbox_id in _RESERVED_ROOT_NAMES:
        raise ValueError("sandbox id uses a reserved name")
    root = workspace_root.resolve(strict=False)
    candidate = (root / sandbox_id).resolve(strict=False)
    if root not in candidate.parents:
        raise ValueError("sandbox id escapes the workspace root")
    return candidate


async def _read_limited(stream: asyncio.StreamReader, limit: int) -> tuple[bytes, bool]:
    chunks: list[bytes] = []
    kept = 0
    truncated = False
    try:
        while chunk := await stream.read(64 * 1024):
            kept_from_chunk = 0
            if kept < limit:
                part = chunk[: limit - kept]
                chunks.append(part)
                kept += len(part)
                kept_from_chunk = len(part)
            if len(chunk) > kept_from_chunk:
                truncated = True
    except asyncio.CancelledError:
        # Return what was collected when a timed-out pipe cannot be drained.
        truncated = True
    return b"".join(chunks), truncated
