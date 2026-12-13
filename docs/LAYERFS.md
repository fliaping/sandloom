# LayerFS workspaces

`SANDBOX_WORKSPACE_BACKEND=layerfs` makes each sandbox's `/workspace` a
[LayerFS](https://github.com/Ephemeral-AI-Lab/layerfs) workspace instead of a
directory. LayerFS keeps committed filesystem history in a Store. With a
PostgreSQL Store shared by every worker, the committed `/workspace` of a
suspended sandbox can be mounted by whichever worker resumes it, so suspend and
resume across workers no longer need an object-store snapshot of `/workspace`.

The default is unchanged: an empty `SANDBOX_WORKSPACE_BACKEND` keeps local or
shared directories, and the object-store snapshots described in
[Suspend and resume](SUSPEND_RESUME.md).

## How it works

- Each sandbox owns one LayerFS project, named from a hash of its id, with one
  branch `work`.
- The worker mounts that branch at the sandbox's `workspace` directory by
  running the LayerFS command as the sandbox UID (LayerFS "host mode"). The
  mount is made through the setuid `fusermount3` without `allow_other`, so the
  kernel lets only that UID reach it. Another sandbox's UID, and root, get
  `Permission denied`.
- The worker itself runs as root, so it cannot read the mount either. File API
  calls, the disk-quota scan and template packaging from `/workspace` run in a
  short-lived helper that drops to the sandbox UID with `setpriv`. The helper
  uses the same descriptor-relative, no-follow access as the directory backend,
  so the path-escape protections are unchanged.
- Commands run inside Bubblewrap as before, after `setpriv` to the sandbox UID,
  and see the mount as `/workspace`.
- The workspace is committed to the Store after every exec (while still holding
  the execution lock, once no other scoped execution of that sandbox is running)
  and after every File API change.
- **Suspend** commits, archives `/home` and `/envs` if snapshotting is enabled,
  and only then unmounts (so a failed snapshot leaves `/workspace` mounted and
  the sandbox usable). **Resume** mounts the branch again, on the same worker or
  on another one. **Release** unmounts and deletes the project (including from a
  shared PostgreSQL Store when the original worker is gone). **Shutdown**
  best-effort commits and unmounts live workspaces.
- `/home`, `/envs`, `/cache` and logs stay ordinary directories on the worker.
  When an object store is configured, a suspend snapshots `/home` and `/envs`
  there, and a resume on another worker restores them. `/workspace` is not part
  of that snapshot.

## Container privileges: unprivileged (default) vs `CAP_SYS_ADMIN`

LayerFS supports two mount modes, reported in `/healthz` as
`worker.layerfs.mount_mode`:

### 1. Unprivileged container (`mount_mode: "userns"`, recommended)

**No `--cap-add SYS_ADMIN` and no `--privileged` are needed.** Only
`--device /dev/fuse` and `--security-opt seccomp=unconfined` (which Bubblewrap
already needs) are required:

```bash
docker run --device /dev/fuse --security-opt seccomp=unconfined \
  -e SANDBOX_INTERNAL_TOKEN=... \
  -e SANDBOX_WORKSPACE_BACKEND=layerfs \
  -e SANDBOX_LAYERFS_POSTGRES_URL=postgres://db:5432/layerfs \
  -e SANDBOX_LAYERFS_POSTGRES_USER=layerfs \
  -e SANDBOX_LAYERFS_POSTGRES_PASSWORD=... \
  sandloom
```

Why this works without `CAP_SYS_ADMIN`:

- Inside a default Docker container, `fusermount3` fails with `EPERM` because
  setuid cannot gain `CAP_SYS_ADMIN` when it is absent from the container's
  capability bounding set.
- A single-UID `unshare --user --map-root-user --mount` avoids that, but maps
  the caller to UID 0 (which LayerFS `--host` refuses) and hides mounts from the
  rest of the worker.
- Sandloom's root worker already has `CAP_SETUID` and `CAP_SETGID` in Docker's
  default capability set. Before starting any threads (in `agent_sandbox.main`),
  when `CAP_SYS_ADMIN` is absent from `CapEff`, the worker calls
  `unshare(CLONE_NEWUSER | CLONE_NEWNS)` while a short-lived child writes a 1:1
  identity `uid_map` and `gid_map` covering the container's mapped UID/GID range
  (for example `0 0 4294967295`) and exits.
- Inside that child user and mount namespace:
  - `CAP_SYS_ADMIN` exists **only** inside the child user namespace (never on
    the host or outer container), which the kernel restricts to userns-safe
    operations such as FUSE (`FS_USERNS_MOUNT`) and `cgroup2`.
  - Every sandbox UID (`20000..59999`) keeps its exact non-root identity, so
    LayerFS `--host` runs normally as the sandbox UID and setuid `fusermount3`
    succeeds.
  - The worker, LayerFS daemons, `uid_helper`, `cgroups`, and Bubblewrap all
    share this mount namespace, so mounts are immediately visible to all of
    them.

Limitations of `mount_mode: "userns"`:

- Must enter the namespace while the worker process is single-threaded (handled
  automatically by `python -m agent_sandbox.main` / `start.sh`).
- Mounts live inside the worker's mount namespace, so an interactive
  `docker exec` shell needs `nsenter -t 1 -m -U` to see live FUSE mounts.
- Host policies that strip capabilities inside unprivileged user namespaces
  (such as Ubuntu 24.04's `kernel.apparmor_restrict_unprivileged_userns=1`)
  block this mode just as they block Bubblewrap; see [Isolation](ISOLATION.md).
- Setuid `fusermount3` must be allowed to elevate within the namespace (not
  blocked by `no-new-privileges:true` / Kubernetes `allowPrivilegeEscalation: false`
  or a `nosuid` rootfs).

### 2. Direct container capability (`mount_mode: "cap_sys_admin"`)

When the worker container is started with `--cap-add SYS_ADMIN` (in addition to
`--device /dev/fuse`), `CAP_SYS_ADMIN` is already in `CapEff`, so the worker
skips creating a child user+mount namespace and mounts directly in the
container's mount namespace:

```bash
docker run --device /dev/fuse --cap-add SYS_ADMIN --security-opt seccomp=unconfined \
  -e SANDBOX_INTERNAL_TOKEN=... \
  -e SANDBOX_WORKSPACE_BACKEND=layerfs \
  -e SANDBOX_LAYERFS_POSTGRES_URL=postgres://db:5432/layerfs \
  -e SANDBOX_LAYERFS_POSTGRES_USER=layerfs \
  -e SANDBOX_LAYERFS_POSTGRES_PASSWORD=... \
  sandloom
```

Tradeoff: initial-userns `CAP_SYS_ADMIN` is a broad container privilege
(disallowed by Kubernetes Pod Security Standards `baseline` and `restricted`).
Prefer `mount_mode: "userns"` unless your host forbids unprivileged user
namespaces or you need mounts visible in the container's initial mount
namespace.

## Requirements

- The worker runs as root (needs `CAP_SETUID` and `CAP_SETGID`, both in
  Docker's default capability set) to drop to sandbox UIDs, write passwd
  entries, and (in unprivileged mode) set up the identity-mapped user namespace.
- `/dev/fuse` in the worker container: start it with `--device /dev/fuse`.
- `--security-opt seccomp=unconfined` (which Bubblewrap needs anyway). Add
  `--security-opt systempaths=unconfined` to also reach `standard` / `strict`
  isolation (PID and cgroup namespaces).
- `fuse3`, whose `fusermount3` is setuid root. The image installs it.
- `fusermount3` refuses a UID that has no `/etc/passwd` entry. The worker adds
  an entry `sbx<uid>` to `/etc/passwd` and `/etc/group` when it first prepares
  that UID, so both files must be writable by the worker.
- The LayerFS binary and its daemon. The daemon must sit at
  `<binary dir>/../bundle/linux-<arch>/layerfs-daemon`.
- For sharing across workers, a PostgreSQL database reachable from every worker.

## Configuration

| Variable | Default | Meaning |
| --- | --- | --- |
| `SANDBOX_WORKSPACE_BACKEND` | empty | `layerfs` enables this backend. |
| `SANDBOX_LAYERFS_BINARY` | `/opt/layerfs/bin/layerfs` | LayerFS command. |
| `SANDBOX_LAYERFS_HOME_ROOT` | `/var/lib/agent-sandbox/layerfs` | One LayerFS home per sandbox UID. |
| `SANDBOX_LAYERFS_STORE` | `sandloom` | Store name. |
| `SANDBOX_LAYERFS_POSTGRES_URL` | empty | Shared PostgreSQL Store. Empty means a SQLite Store per UID, readable only on this worker. |
| `SANDBOX_LAYERFS_POSTGRES_USER` | empty | PostgreSQL user. |
| `SANDBOX_LAYERFS_POSTGRES_PASSWORD` | empty | PostgreSQL password. |

`/healthz` reports `worker.workspace_backend`, and with LayerFS a
`worker.layerfs` object naming the Store kind, whether it is shared, and
`mount_mode` (`"userns"` or `"cap_sys_admin"`).

A home records the projects of a PostgreSQL Store when it connects, and does not
see projects that another home creates later. Before it concludes that a
sandbox's project does not exist, the worker runs `layerfs store upgrade`, which
records those projects even when the Store format is already current. It also
attaches the host machine to the Store, which host-mode mounts on PostgreSQL
require.

## Caveats

- **Crash window.** Changes are committed after each exec and File API change.
  If the worker or the LayerFS daemon dies before the next commit, writes since
  the last commit are lost. A background process that keeps writing after its
  exec returned is committed only by a later commit.
- **`/home` and `/envs` across workers.** They move to another worker only
  through the object-store snapshot. Without an object store, a resume on
  another worker starts them empty.
- **Lost worker with a live mount.** Fencing stops two live workers from running
  one sandbox. If a worker becomes unreachable while a sandbox is running and the
  sandbox is later placed elsewhere, the old mount can stay on the old worker
  until its orphan cleanup unmounts it. Both mounts write to the same branch,
  and LayerFS merges or refuses commits by its own rules; do not rely on writes
  made on the unreachable worker.
- **Disk quota** on the mount is measured by allocated blocks as the sandbox
  UID reports them, on the same periodic schedule as directories.
- **Quota kills and LayerFS processes.** The LayerFS daemon and host worker of
  a sandbox run as the sandbox UID. Enforcement that kills processes of that UID
  skips them by verifying `/proc/<pid>/exe` against the host-only LayerFS binary
  and daemon paths (which are never mounted inside Bubblewrap) and excluding any
  process inside `/sandboxes/...` execution cgroups. Because `/proc/<pid>/exe`
  cannot be forged by a sandbox command, this protects the daemon even with
  `SANDBOX_CGROUP_MODE=off` without letting a sandbox command spoof `argv` to
  evade kills.
- **PID namespace recommended (`standard` or `strict` isolation).** Because the
  LayerFS daemon runs as the sandbox's own UID, at `basic` isolation (no PID
  namespace) a sandbox command can signal (`kill -9`) its own LayerFS daemon and
  drop its own `/workspace` mount until recovery. Running at `standard` or
  `strict` isolation (`--unshare-pid`) prevents sandbox processes from seeing or
  signaling the daemon.
- **LayerFS maturity.** LayerFS 2.0.0 is released as source only, its release
  gates were waived by its owner, and it claims no power-loss durability. Treat
  it as a young dependency and keep data you cannot rebuild elsewhere too.
- SQLite Stores are not shared between workers. A SQLite Store also cannot live
  on overlayfs, which is the usual container root filesystem ("does not carry
  SQLite locks between kernels"); put `SANDBOX_LAYERFS_HOME_ROOT` on ext4, xfs
  or btrfs, or use PostgreSQL, which works on any container filesystem.
- **Worker restart.** Graceful shutdown best-effort commits and unmounts active
  workspaces. An ungraceful restart loses live FUSE mounts; the next resolve of
  a sandbox it owned creates it again, clearing any dead mount first and
  remounting the committed branch.
