package workspace

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"sort"
	"strings"

	"golang.org/x/sys/unix"
)

const dirFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC

// ClientError marks a 400-class validation/path error (Python ValueError equivalent).
type ClientError struct {
	Msg string
}

func (e *ClientError) Error() string { return e.Msg }

func clientErr(msg string) error { return &ClientError{Msg: msg} }

// Parts canonicalizes virtual /workspace paths lexically without touching the filesystem.
func Parts(rawPath string) ([]string, error) {
	if strings.ContainsRune(rawPath, 0) {
		return nil, clientErr("file path may not contain .. or NUL")
	}
	for _, seg := range strings.Split(rawPath, "/") {
		if seg == ".." {
			return nil, clientErr("file path may not contain .. or NUL")
		}
	}
	normalized := strings.TrimRight(rawPath, "/")
	if normalized == "" {
		normalized = "/workspace"
	}
	rel := ""
	if normalized != "/workspace" {
		rel = strings.TrimPrefix(normalized, "/workspace/")
	}
	rel = strings.TrimLeft(rel, "/")
	if rel == "" {
		return []string{}, nil
	}
	var out []string
	for _, seg := range strings.Split(rel, "/") {
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			return nil, clientErr("file path may not contain .. or NUL")
		}
		out = append(out, seg)
	}
	return out, nil
}

// OpenDirectory pins a directory fd by walking parts with openat(O_NOFOLLOW|O_DIRECTORY).
func OpenDirectory(root string, parts []string, create bool, prepare func(fd int) error) (int, error) {
	for _, name := range parts {
		if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\x00") {
			return -1, clientErr("invalid directory component")
		}
	}
	fd, err := unix.Open(root, dirFlags, 0)
	if err != nil {
		return -1, err
	}
	if prepare != nil {
		if err := prepare(fd); err != nil {
			_ = unix.Close(fd)
			return -1, err
		}
	}
	for _, name := range parts {
		if create {
			if err := unix.Mkdirat(fd, name, 0o700); err != nil && !errors.Is(err, unix.EEXIST) {
				_ = unix.Close(fd)
				return -1, err
			}
		}
		child, err := unix.Openat(fd, name, dirFlags, 0)
		_ = unix.Close(fd)
		if err != nil {
			return -1, err
		}
		fd = child
		if prepare != nil {
			if err := prepare(fd); err != nil {
				_ = unix.Close(fd)
				return -1, err
			}
		}
	}
	return fd, nil
}

func mapFileError(err error) error {
	if err == nil {
		return nil
	}
	var ce *ClientError
	if errors.As(err, &ce) {
		return err
	}
	switch {
	case errors.Is(err, unix.ENOENT):
		return clientErr("path does not exist")
	case errors.Is(err, unix.ENOTDIR):
		return clientErr("path is not a directory or traverses a symlink")
	case errors.Is(err, unix.ELOOP):
		return clientErr("file path may not traverse symlinks")
	case errors.Is(err, unix.EEXIST):
		return clientErr("path already exists")
	case errors.Is(err, unix.ENOTEMPTY), errors.Is(err, unix.EBUSY):
		return clientErr("directory is not empty or is busy")
	default:
		return clientErr("workspace operation could not be completed")
	}
}

// Entry describes one entry returned by Files.List.
type Entry struct {
	Name       string  `json:"name"`
	Path       string  `json:"path"`
	Type       string  `json:"type"`
	SizeBytes  int64   `json:"size_bytes"`
	ModifiedAt float64 `json:"modified_at"`
	Mode       int     `json:"mode"`
}

// Files performs descriptor-relative File API operations on a workspace root.
type Files struct {
	Workspace string
	UID       int
}

func (f *Files) secure(fd int) error {
	if os.Geteuid() == 0 && f.UID > 0 {
		if err := unix.Fchown(fd, f.UID, f.UID); err != nil {
			return err
		}
	}
	return unix.Fchmod(fd, 0o700)
}

func (f *Files) openDir(parts []string, create, secure bool, label string) (int, error) {
	var prep func(int) error
	if secure {
		prep = f.secure
	}
	fd, err := OpenDirectory(f.Workspace, parts, create, prep)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			prefix := ""
			if label != "" && label != "path" {
				prefix = label + " "
			}
			return -1, clientErr(prefix + "parent directory does not exist")
		}
		return -1, mapFileError(err)
	}
	return fd, nil
}

func (f *Files) Read(rawPath string, limit int64) ([]byte, error) {
	if limit < 1 {
		return nil, clientErr("file size limit must be positive")
	}
	parts, err := Parts(rawPath)
	if err != nil {
		return nil, err
	}
	if len(parts) == 0 {
		return nil, clientErr("path is not a regular file")
	}
	parent, err := f.openDir(parts[:len(parts)-1], false, false, "path")
	if err != nil {
		return nil, err
	}
	defer unix.Close(parent)

	fd, err := unix.Openat(parent, parts[len(parts)-1], unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, mapFileError(err)
	}
	defer unix.Close(fd)

	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return nil, mapFileError(err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return nil, clientErr("path is not a regular file")
	}
	if st.Size > limit {
		return nil, clientErr("file exceeds the sandbox File API size limit")
	}
	capSize := st.Size
	if capSize < 0 {
		capSize = 0
	}
	// Pre-allocate exact file size + 1 byte to detect concurrent growth past limit in a single read.
	buf := make([]byte, capSize+1)
	var total int64
	for {
		if total >= int64(len(buf)) {
			nextCap := int64(len(buf)) * 2
			if nextCap > limit+1 {
				nextCap = limit + 1
			}
			if nextCap <= total {
				return nil, clientErr("file exceeds the sandbox File API size limit")
			}
			grown := make([]byte, nextCap)
			copy(grown, buf[:total])
			buf = grown
		}
		n, rerr := unix.Read(fd, buf[total:])
		if n > 0 {
			total += int64(n)
			if total > limit {
				return nil, clientErr("file exceeds the sandbox File API size limit")
			}
		}
		if rerr != nil {
			if errors.Is(rerr, unix.EINTR) {
				continue
			}
			return nil, mapFileError(rerr)
		}
		if n == 0 {
			break
		}
	}
	return buf[:total], nil
}

func (f *Files) Write(rawPath string, content []byte) error {
	parts, err := Parts(rawPath)
	if err != nil {
		return err
	}
	if len(parts) == 0 {
		return clientErr("cannot write the workspace root")
	}
	parent, err := f.openDir(parts[:len(parts)-1], true, true, "path")
	if err != nil {
		return err
	}
	defer unix.Close(parent)

	name := parts[len(parts)-1]
	var existing unix.Stat_t
	if err := unix.Fstatat(parent, name, &existing, unix.AT_SYMLINK_NOFOLLOW); err == nil {
		if existing.Mode&unix.S_IFMT != unix.S_IFREG {
			return clientErr("path is not a regular file")
		}
	} else if !errors.Is(err, unix.ENOENT) {
		return mapFileError(err)
	}

	var rnd [16]byte
	_, _ = rand.Read(rnd[:])
	tmp := ".sandbox-write-" + hex.EncodeToString(rnd[:])
	fd, err := unix.Openat(parent, tmp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return mapFileError(err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = unix.Unlinkat(parent, tmp, 0)
		}
	}()
	for written := 0; written < len(content); {
		n, werr := unix.Write(fd, content[written:])
		if n > 0 {
			written += n
		}
		if werr != nil {
			if errors.Is(werr, unix.EINTR) {
				continue
			}
			_ = unix.Close(fd)
			return mapFileError(werr)
		}
	}
	if os.Geteuid() == 0 && f.UID > 0 {
		if err := unix.Fchown(fd, f.UID, f.UID); err != nil {
			_ = unix.Close(fd)
			return mapFileError(err)
		}
	}
	if err := unix.Fchmod(fd, 0o600); err != nil {
		_ = unix.Close(fd)
		return mapFileError(err)
	}
	if err := unix.Close(fd); err != nil {
		return mapFileError(err)
	}
	if err := unix.Renameat(parent, tmp, parent, name); err != nil {
		return mapFileError(err)
	}
	cleanup = false
	return nil
}

func (f *Files) List(rawPath string, limit, offset int) ([]Entry, int, bool, error) {
	parts, err := Parts(rawPath)
	if err != nil {
		return nil, 0, false, err
	}
	dirFD, err := f.openDir(parts, false, false, "path")
	if err != nil {
		return nil, 0, false, err
	}
	// Dup so os.File.Readdirnames doesn't close our parent fd before Fstatat.
	dupFD, err := unix.Dup(dirFD)
	if err != nil {
		_ = unix.Close(dirFD)
		return nil, 0, false, mapFileError(err)
	}
	defer unix.Close(dirFD)

	dirFile := os.NewFile(uintptr(dupFD), "dir")
	names, err := dirFile.Readdirnames(-1)
	_ = dirFile.Close()
	if err != nil {
		return nil, 0, false, mapFileError(err)
	}
	sort.Strings(names)
	total := len(names)
	start := offset
	if start > total {
		start = total
	}
	end := start + limit
	if end > total {
		end = total
	}
	entries := make([]Entry, 0, end-start)
	for _, name := range names[start:end] {
		var st unix.Stat_t
		if err := unix.Fstatat(dirFD, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			if errors.Is(err, unix.ENOENT) {
				continue
			}
			continue
		}
		kind := "file"
		switch st.Mode & unix.S_IFMT {
		case unix.S_IFLNK:
			kind = "symlink"
		case unix.S_IFDIR:
			kind = "directory"
		}
		fullPath := path.Join(append([]string{"/workspace"}, append(append([]string{}, parts...), name)...)...)
		mtime := float64(st.Mtim.Sec) + float64(st.Mtim.Nsec)/1e9
		entries = append(entries, Entry{
			Name:       name,
			Path:       fullPath,
			Type:       kind,
			SizeBytes:  st.Size,
			ModifiedAt: mtime,
			Mode:       int(st.Mode & 0o7777),
		})
	}
	return entries, total, offset+limit < total, nil
}

func (f *Files) Mkdir(rawPath string, parents bool) error {
	parts, err := Parts(rawPath)
	if err != nil {
		return err
	}
	if len(parts) == 0 {
		return clientErr("cannot create the workspace root")
	}
	parent, err := f.openDir(parts[:len(parts)-1], parents, true, "path")
	if err != nil {
		return err
	}
	defer unix.Close(parent)

	name := parts[len(parts)-1]
	if err := unix.Mkdirat(parent, name, 0o700); err != nil {
		if !(errors.Is(err, unix.EEXIST) && parents) {
			return mapFileError(err)
		}
	}
	fd, err := unix.Openat(parent, name, dirFlags, 0)
	if err != nil {
		return mapFileError(err)
	}
	defer unix.Close(fd)
	if err := f.secure(fd); err != nil {
		return mapFileError(err)
	}
	return nil
}

func removeAt(parent int, name string, recursive bool) error {
	var st unix.Stat_t
	if err := unix.Fstatat(parent, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return unix.Unlinkat(parent, name, 0)
	}
	if !recursive {
		return unix.Unlinkat(parent, name, unix.AT_REMOVEDIR)
	}
	return removeDirRecursive(parent, name)
}

func removeDirRecursive(parent int, name string) error {
	childFD, err := unix.Openat(parent, name, dirFlags, 0)
	if err != nil {
		return err
	}
	dupFD, err := unix.Dup(childFD)
	if err != nil {
		_ = unix.Close(childFD)
		return err
	}
	f := os.NewFile(uintptr(dupFD), name)
	names, err := f.Readdirnames(-1)
	_ = f.Close()
	if err != nil {
		_ = unix.Close(childFD)
		return err
	}
	for _, entry := range names {
		var st unix.Stat_t
		if err := unix.Fstatat(childFD, entry, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			if errors.Is(err, unix.ENOENT) {
				continue
			}
			_ = unix.Close(childFD)
			return err
		}
		if st.Mode&unix.S_IFMT == unix.S_IFDIR {
			if err := removeDirRecursive(childFD, entry); err != nil {
				_ = unix.Close(childFD)
				return err
			}
		} else {
			if err := unix.Unlinkat(childFD, entry, 0); err != nil && !errors.Is(err, unix.ENOENT) {
				_ = unix.Close(childFD)
				return err
			}
		}
	}
	_ = unix.Close(childFD)
	return unix.Unlinkat(parent, name, unix.AT_REMOVEDIR)
}

func (f *Files) Delete(rawPath string, recursive bool) error {
	parts, err := Parts(rawPath)
	if err != nil {
		return err
	}
	if len(parts) == 0 {
		return clientErr("cannot delete the workspace root")
	}
	parent, err := f.openDir(parts[:len(parts)-1], false, false, "path")
	if err != nil {
		return err
	}
	defer unix.Close(parent)
	return mapFileError(removeAt(parent, parts[len(parts)-1], recursive))
}

func sliceHasPrefix(a, b []string) bool {
	if len(b) > len(a) {
		return false
	}
	for i := range b {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func (f *Files) Move(source, destination string, overwrite bool) error {
	src, err := Parts(source)
	if err != nil {
		return err
	}
	dst, err := Parts(destination)
	if err != nil {
		return err
	}
	if len(src) == 0 || len(dst) == 0 {
		return clientErr("cannot move the workspace root")
	}
	if len(src) == len(dst) && sliceHasPrefix(src, dst) {
		return nil
	}
	srcParent, err := f.openDir(src[:len(src)-1], false, false, "source")
	if err != nil {
		return err
	}
	defer unix.Close(srcParent)
	dstParent, err := f.openDir(dst[:len(dst)-1], false, true, "destination")
	if err != nil {
		return err
	}
	defer unix.Close(dstParent)

	srcName := src[len(src)-1]
	dstName := dst[len(dst)-1]
	var srcSt unix.Stat_t
	if err := unix.Fstatat(srcParent, srcName, &srcSt, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return clientErr("source path does not exist")
		}
		return mapFileError(err)
	}
	var dstSt unix.Stat_t
	if err := unix.Fstatat(dstParent, dstName, &dstSt, unix.AT_SYMLINK_NOFOLLOW); err == nil {
		if !overwrite {
			return clientErr("destination already exists")
		}
		if dstSt.Mode&unix.S_IFMT == unix.S_IFDIR {
			if sliceHasPrefix(src, dst) || sliceHasPrefix(dst, src) {
				return clientErr("cannot move overlapping directories")
			}
			if err := removeAt(dstParent, dstName, true); err != nil {
				return mapFileError(err)
			}
		}
	} else if !errors.Is(err, unix.ENOENT) {
		return mapFileError(err)
	}
	if err := unix.Renameat(srcParent, srcName, dstParent, dstName); err != nil {
		return mapFileError(err)
	}
	return nil
}

// IsMountAlive returns whether target is a live mountpoint accessible to the current UID.
func IsMountAlive(target string) bool {
	var st, parentSt unix.Stat_t
	if err := unix.Stat(target, &st); err != nil {
		return false
	}
	if err := unix.Stat(path.Dir(target), &parentSt); err != nil {
		return false
	}
	if st.Dev == parentSt.Dev && st.Ino != parentSt.Ino {
		return false
	}
	f, err := os.Open(target)
	if err != nil {
		return false
	}
	defer f.Close()
	_, err = f.Readdirnames(1)
	return err == nil || errors.Is(err, io.EOF)
}

// HelperError marks an internal uid-helper failure (503).
type HelperError struct {
	Msg string
}

func (e *HelperError) Error() string { return e.Msg }

// SourceOpenError marks an error opening a template source directory (400).
type SourceOpenError struct {
	Msg string
}

func (e *SourceOpenError) Error() string { return e.Msg }

// Unused fmt guard
var _ = fmt.Sprint
