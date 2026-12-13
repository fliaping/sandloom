//go:build linux && cgo

package layerfs

/*
#define _GNU_SOURCE
#include <errno.h>
#include <fcntl.h>
#include <sched.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/wait.h>
#include <unistd.h>

static int sandloom_in_fuse_userns = 0;
static char sandloom_userns_error[512] = {0};

static int has_cap_eff(int bit) {
    FILE *f = fopen("/proc/self/status", "r");
    if (!f) return 0;
    char line[256];
    int found = 0;
    while (fgets(line, sizeof(line), f)) {
        if (strncmp(line, "CapEff:", 7) == 0) {
            unsigned long long mask = strtoull(line + 7, NULL, 16);
            found = (mask & (1ULL << bit)) ? 1 : 0;
            break;
        }
    }
    fclose(f);
    return found;
}

static int build_identity_map(const char *path, char *out, size_t out_sz) {
    FILE *f = fopen(path, "r");
    if (!f) return -1;
    char line[256];
    size_t pos = 0;
    while (fgets(line, sizeof(line), f)) {
        unsigned long long inside = 0, outside = 0, length = 0;
        if (sscanf(line, "%llu %llu %llu", &inside, &outside, &length) == 3 && length > 0) {
            int n = snprintf(out + pos, out_sz - pos, "%llu %llu %llu\n", inside, inside, length);
            if (n <= 0 || pos + (size_t)n >= out_sz) {
                fclose(f);
                return -1;
            }
            pos += (size_t)n;
        }
    }
    fclose(f);
    return pos > 0 ? 0 : -1;
}

static int write_all_file(const char *path, const char *data) {
    int fd = open(path, O_WRONLY);
    if (fd < 0) return -1;
    size_t len = strlen(data);
    ssize_t n = write(fd, data, len);
    int saved = errno;
    close(fd);
    errno = saved;
    return (n == (ssize_t)len) ? 0 : -1;
}

// Runs BEFORE the Go runtime spawns any OS threads, so PID 1 itself can enter an
// identity-mapped user+mount namespace when SANDBOX_WORKSPACE_BACKEND=layerfs
// and CAP_SYS_ADMIN is absent (default unprivileged Docker container).
__attribute__((constructor))
static void sandloom_enter_fuse_userns(void) {
    const char *backend = getenv("SANDBOX_WORKSPACE_BACKEND");
    if (!backend || strcmp(backend, "layerfs") != 0) {
        return;
    }
    if (has_cap_eff(21)) { // CAP_SYS_ADMIN already present
        return;
    }
    if (geteuid() != 0) {
        snprintf(sandloom_userns_error, sizeof(sandloom_userns_error), "SANDBOX_LAYERFS_REQUIRES_ROOT");
        return;
    }
    if (!has_cap_eff(7) || !has_cap_eff(6)) { // CAP_SETUID && CAP_SETGID
        snprintf(sandloom_userns_error, sizeof(sandloom_userns_error),
                 "SANDBOX_LAYERFS_CAP_SYS_ADMIN_REQUIRED: missing CAP_SYS_ADMIN and CAP_SETUID/CAP_SETGID");
        return;
    }
    char umap[2048] = {0}, gmap[2048] = {0};
    if (build_identity_map("/proc/self/uid_map", umap, sizeof(umap)) != 0 ||
        build_identity_map("/proc/self/gid_map", gmap, sizeof(gmap)) != 0) {
        snprintf(sandloom_userns_error, sizeof(sandloom_userns_error),
                 "SANDBOX_LAYERFS_USERNS_FAILED: cannot read uid_map/gid_map");
        return;
    }
    int p1[2], p2[2];
    if (pipe(p1) != 0 || pipe(p2) != 0) {
        snprintf(sandloom_userns_error, sizeof(sandloom_userns_error),
                 "SANDBOX_LAYERFS_USERNS_FAILED: pipe failed");
        return;
    }
    pid_t ppid = getpid();
    pid_t child = fork();
    if (child < 0) {
        close(p1[0]); close(p1[1]); close(p2[0]); close(p2[1]);
        snprintf(sandloom_userns_error, sizeof(sandloom_userns_error),
                 "SANDBOX_LAYERFS_USERNS_FAILED: fork failed: %s", strerror(errno));
        return;
    }
    if (child == 0) {
        close(p1[1]); close(p2[0]);
        char sig = 0;
        if (read(p1[0], &sig, 1) == 1 && sig == 'U') {
            char upath[64], gpath[64];
            snprintf(upath, sizeof(upath), "/proc/%d/uid_map", (int)ppid);
            snprintf(gpath, sizeof(gpath), "/proc/%d/gid_map", (int)ppid);
            if (write_all_file(upath, umap) == 0 && write_all_file(gpath, gmap) == 0) {
                char ok = 'K';
                (void)!write(p2[1], &ok, 1);
            } else {
                char msg[256];
                int n = snprintf(msg, sizeof(msg), "E:map write failed: %s", strerror(errno));
                if (n > 0) (void)!write(p2[1], msg, (size_t)n);
            }
        }
        close(p1[0]); close(p2[1]);
        _exit(0);
    }
    close(p1[0]); close(p2[1]);
    if (unshare(CLONE_NEWUSER | CLONE_NEWNS) != 0) {
        int saved = errno;
        char fail = 'F';
        (void)!write(p1[1], &fail, 1);
        close(p1[1]); close(p2[0]);
        waitpid(child, NULL, 0);
        snprintf(sandloom_userns_error, sizeof(sandloom_userns_error),
                 "SANDBOX_LAYERFS_USERNS_FAILED: unshare failed: %s", strerror(saved));
        return;
    }
    char go = 'U';
    (void)!write(p1[1], &go, 1);
    close(p1[1]);
    char reply[256] = {0};
    ssize_t rn = read(p2[0], reply, sizeof(reply) - 1);
    close(p2[0]);
    waitpid(child, NULL, 0);
    if (rn <= 0 || reply[0] != 'K') {
        snprintf(sandloom_userns_error, sizeof(sandloom_userns_error),
                 "SANDBOX_LAYERFS_USERNS_FAILED: %s", rn > 0 ? reply : "no child reply");
        return;
    }
    if (!has_cap_eff(21)) {
        snprintf(sandloom_userns_error, sizeof(sandloom_userns_error),
                 "SANDBOX_LAYERFS_USERNS_NO_CAPS: new user namespace has no CAP_SYS_ADMIN");
        return;
    }
    sandloom_in_fuse_userns = 1;
}

static int get_in_fuse_userns(void) { return sandloom_in_fuse_userns; }
static const char* get_userns_error(void) { return sandloom_userns_error; }
*/
import "C"

import (
	"fmt"
	"os"
)

func EnteredFuseUserNS() bool {
	return C.get_in_fuse_userns() != 0
}

func CheckFuseMountMode(uidStart, uidEnd int) (string, error) {
	if errMsg := C.GoString(C.get_userns_error()); errMsg != "" {
		return "", &Error{Code: errMsg}
	}
	if EnteredFuseUserNS() {
		umap, _ := os.ReadFile("/proc/self/uid_map")
		gmap, _ := os.ReadFile("/proc/self/gid_map")
		if !IDMapCovers(string(umap), uidStart, uidEnd) || !IDMapCovers(string(gmap), uidStart, uidEnd) {
			return "", &Error{Code: fmt.Sprintf("SANDBOX_LAYERFS_UID_MAP_TOO_SMALL: container id map does not cover %d-%d", uidStart, uidEnd)}
		}
		return "userns", nil
	}
	if HasEffectiveCapability(CapSysAdmin, "/proc/self/status") {
		return "cap_sys_admin", nil
	}
	return "", &Error{Code: "SANDBOX_LAYERFS_CAP_SYS_ADMIN_REQUIRED: missing CAP_SYS_ADMIN and userns setup did not run"}
}
