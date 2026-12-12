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
- The workspace is committed to the Store after every exec (once no scoped
  execution of that sandbox is still running) and after every File API change.
- **Suspend** commits, then unmounts. **Resume** mounts the branch again, on the
  same worker or on another one. **Release** unmounts and deletes the project.
- `/home`, `/envs`, `/cache` and logs stay ordinary directories on the worker.
  When an object store is configured, a suspend snapshots `/home` and `/envs`
  there, and a resume on another worker restores them. `/workspace` is not part
  of that snapshot.

## The worker container needs `CAP_SYS_ADMIN`

**Mounting LayerFS in a container needs `--cap-add SYS_ADMIN` in addition to
`--device /dev/fuse`.** With `/dev/fuse` alone, creating a sandbox fails with
`SANDBOX_LAYERFS_MOUNT_FAILED` (`fusermount3: mount failed: Operation not
permitted`).

The cause, traced with `strace` on this host (Docker default capabilities,
seccomp disabled, no AppArmor loaded): `fusermount3` is setuid root and opens
`/dev/fuse` successfully, but its `mount("layerfs", ..., "fuse", ...)` call
returns `EPERM`. A setuid helper cannot gain a capability that is missing from
the container's capability bounding set, and Docker leaves `CAP_SYS_ADMIN` out
of that set by default. `--privileged` also works but grants far more.

Alternatives tried in a container with `/dev/fuse`, no `SYS_ADMIN` and no
`--privileged`:

| Approach | Result |
| --- | --- |
| setuid `fusermount3` as the sandbox UID | fails: `mount(2)` returns `EPERM` |
| `fuse-overlayfs` (also uses `fusermount3`) | fails the same way |
| new user namespace only | fails the same way: the container's mount namespace is owned by the initial user namespace |
| new user namespace plus new mount namespace | the FUSE mount succeeds, but it is visible only inside that mount namespace; the container root cannot propagate mounts out (root is private, and changing propagation is denied), and LayerFS `--host` refuses to run as root, which the caller is inside a namespace mapped to root |
| mount inside Bubblewrap's user namespace | fails: Bubblewrap empties the capability bounding set |
| mount on the host and bind into the container, or pass a mounted fd | not verified; either needs a privileged process outside the container to perform the mount, so the deployment as a whole is not unprivileged |

No approach tried mounts LayerFS inside a genuinely unprivileged container.

## Requirements

- The worker runs as root. It needs that to drop to sandbox UIDs and to add
  passwd entries.
- `/dev/fuse` in the worker container: start it with `--device /dev/fuse`.
- `CAP_SYS_ADMIN` in the worker container: start it with `--cap-add SYS_ADMIN`.
  Inside a container, `fusermount3` fails with `mount failed: Operation not
  permitted` without it, even though `fusermount3` is setuid. This is the same
  capability the isolation tests already give the worker; the container does
  not need `--privileged`. Keep `--security-opt seccomp=unconfined`, which
  Bubblewrap needs anyway.
- `fuse3`, whose `fusermount3` is setuid root. The image installs it.
- `fusermount3` refuses a UID that has no `/etc/passwd` entry. The worker adds
  an entry `sbx<uid>` for a sandbox UID when it first prepares that UID, so
  `/etc/passwd` and `/etc/group` must be writable by the worker.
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
`worker.layerfs` object naming the Store kind and whether it is shared.

Example worker:

```bash
docker run --device /dev/fuse --cap-add SYS_ADMIN --security-opt seccomp=unconfined \
  -e SANDBOX_INTERNAL_TOKEN=... \
  -e SANDBOX_WORKSPACE_BACKEND=layerfs \
  -e SANDBOX_LAYERFS_POSTGRES_URL=postgres://db:5432/layerfs \
  -e SANDBOX_LAYERFS_POSTGRES_USER=layerfs \
  -e SANDBOX_LAYERFS_POSTGRES_PASSWORD=... \
  sandloom
```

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
  a sandbox run as the sandbox UID. Enforcement that kills every process of
  that UID therefore skips them, identified by their command line and by
  running outside the sandbox execution cgroups (`/sandboxes/...`). This
  relies on cgroups being enabled; with `SANDBOX_CGROUP_MODE=off`, a quota
  kill can still stop the daemon and leave a dead mount.
- **LayerFS maturity.** LayerFS 2.0.0 is released as source only, its release
  gates were waived by its owner, and it claims no power-loss durability. Treat
  it as a young dependency and keep data you cannot rebuild elsewhere too.
- SQLite Stores are not shared between workers. A SQLite Store also cannot live
  on overlayfs, which is the usual container root filesystem ("does not carry
  SQLite locks between kernels"); put `SANDBOX_LAYERFS_HOME_ROOT` on ext4, xfs
  or btrfs, or use PostgreSQL, which works on any container filesystem.
- **Worker restart.** A restarted worker loses its FUSE mounts. The next
  resolve of a sandbox it owned creates it again, and the create mounts the
  committed branch, clearing a dead mount first if one is left.
