package archive

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"time"

	"golang.org/x/sys/unix"
)

const dirFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC

// ArchiveError indicates a source changed, is unsupported, or exceeded snapshot limits.
type ArchiveError struct {
	Msg string
}

func (e *ArchiveError) Error() string { return e.Msg }

// Limits bounds descriptor-relative directory snapshots.
type Limits struct {
	MaxSourceBytes  int64   `json:"max_source_bytes"`
	MaxArchiveBytes *int64  `json:"max_archive_bytes"`
	MaxEntries      int     `json:"max_entries"`
	MaxDepth        int     `json:"max_depth"`
	TimeoutSeconds  float64 `json:"timeout_seconds"`
}

func DefaultLimits() Limits {
	return Limits{
		MaxSourceBytes: 8 * 1024 * 1024 * 1024,
		MaxEntries:     200_000,
		MaxDepth:       128,
		TimeoutSeconds: 600.0,
	}
}

func (l Limits) Validate() error {
	if l.MaxSourceBytes < 1 || l.MaxEntries < 1 {
		return errors.New("snapshot size and entry limits must be positive")
	}
	if l.MaxArchiveBytes != nil && *l.MaxArchiveBytes < 1 {
		return errors.New("snapshot archive limit must be positive")
	}
	if l.MaxDepth < 1 || l.MaxDepth > 256 {
		return errors.New("snapshot depth limit must be between 1 and 256")
	}
	if math.IsNaN(l.TimeoutSeconds) || math.IsInf(l.TimeoutSeconds, 0) || l.TimeoutSeconds <= 0 {
		return errors.New("snapshot timeout must be positive and finite")
	}
	return nil
}

type fileIdentity struct {
	dev  uint64
	ino  uint64
	kind uint32
}

type fileVersion struct {
	size  int64
	mtime int64
	ctime int64
}

func identityOf(st *unix.Stat_t) fileIdentity {
	return fileIdentity{dev: uint64(st.Dev), ino: st.Ino, kind: uint32(st.Mode) & unix.S_IFMT}
}

func versionOf(st *unix.Stat_t) fileVersion {
	return fileVersion{
		size:  st.Size,
		mtime: st.Mtim.Sec*1e9 + st.Mtim.Nsec,
		ctime: st.Ctim.Sec*1e9 + st.Ctim.Nsec,
	}
}

type archiveOutput struct {
	raw        *os.File
	limits     Limits
	checkpoint func() error
	digest     hash.Hash
	size       int64
}

func (ao *archiveOutput) Write(p []byte) (int, error) {
	if err := ao.checkpoint(); err != nil {
		return 0, err
	}
	if ao.limits.MaxArchiveBytes != nil && ao.size+int64(len(p)) > *ao.limits.MaxArchiveBytes {
		return 0, &ArchiveError{Msg: fmt.Sprintf("template archive is over the %d byte limit", *ao.limits.MaxArchiveBytes)}
	}
	n, err := ao.raw.Write(p)
	if n > 0 {
		_, _ = ao.digest.Write(p[:n])
		ao.size += int64(n)
	}
	return n, err
}

type snapshotReader struct {
	r          io.Reader
	checkpoint func() error
}

func (sr *snapshotReader) Read(p []byte) (int, error) {
	if err := sr.checkpoint(); err != nil {
		return 0, err
	}
	return sr.r.Read(p)
}

type snapshotState struct {
	limits      Limits
	deadline    time.Time
	entries     int
	sourceBytes int64
}

func (s *snapshotState) checkpoint() error {
	if !time.Now().Before(s.deadline) {
		return &ArchiveError{Msg: "template snapshot exceeded its time limit"}
	}
	return nil
}

// SnapshotDirectory archives a directory path into a reproducible PAX tar.gz.
func SnapshotDirectory(sourcePath, destination string, limits Limits) (string, int64, error) {
	fd, err := unix.Open(sourcePath, dirFlags, 0)
	if err != nil {
		return "", 0, err
	}
	defer unix.Close(fd)
	return SnapshotFD(fd, destination, limits)
}

// SnapshotFD archives an already-pinned directory file descriptor without closing it.
func SnapshotFD(dirFD int, destination string, limits Limits) (string, int64, error) {
	if err := limits.Validate(); err != nil {
		return "", 0, err
	}
	dupFD, err := unix.Dup(dirFD)
	if err != nil {
		return "", 0, err
	}
	defer unix.Close(dupFD)

	var rootSt unix.Stat_t
	if err := unix.Fstat(dupFD, &rootSt); err != nil {
		return "", 0, err
	}
	if rootSt.Mode&unix.S_IFMT != unix.S_IFDIR {
		return "", 0, &ArchiveError{Msg: "template source is not a directory"}
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil {
		return "", 0, err
	}
	outFile, err := os.Create(destination)
	if err != nil {
		return "", 0, err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = outFile.Close()
			_ = os.Remove(destination)
		}
	}()

	state := &snapshotState{
		limits:   limits,
		deadline: time.Now().Add(time.Duration(limits.TimeoutSeconds * float64(time.Second))),
	}
	ao := &archiveOutput{
		raw:        outFile,
		limits:     limits,
		checkpoint: state.checkpoint,
		digest:     sha256.New(),
	}
	gz, err := gzip.NewWriterLevel(ao, 6)
	if err != nil {
		return "", 0, err
	}
	gz.ModTime = time.Time{}
	gz.Name = ""
	tw := tar.NewWriter(gz)

	if err := state.walk(dupFD, "", 1, tw); err != nil {
		return "", 0, err
	}
	if err := tw.Close(); err != nil {
		return "", 0, err
	}
	if err := gz.Close(); err != nil {
		return "", 0, err
	}
	if err := state.checkpoint(); err != nil {
		return "", 0, err
	}
	if err := outFile.Close(); err != nil {
		return "", 0, err
	}
	cleanup = false
	return "sha256:" + hex.EncodeToString(ao.digest.Sum(nil)), ao.size, nil
}

func (s *snapshotState) walk(dirFD int, prefix string, depth int, tw *tar.Writer) error {
	if err := s.checkpoint(); err != nil {
		return err
	}
	dupFD, err := unix.Dup(dirFD)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(dupFD), "dir")
	names, err := f.Readdirnames(-1)
	_ = f.Close()
	if err != nil {
		return err
	}
	for range names {
		if err := s.checkpoint(); err != nil {
			return err
		}
		s.entries++
		if s.entries > s.limits.MaxEntries {
			return &ArchiveError{Msg: "template snapshot exceeded its entry limit"}
		}
	}
	sort.Strings(names)
	for _, name := range names {
		if err := s.checkpoint(); err != nil {
			return err
		}
		if depth > s.limits.MaxDepth {
			return &ArchiveError{Msg: "template snapshot exceeded its depth limit"}
		}
		arcname := name
		if prefix != "" {
			arcname = prefix + "/" + name
		}
		var before unix.Stat_t
		if err := unix.Fstatat(dirFD, name, &before, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return err
		}
		hdr := &tar.Header{
			Name:   arcname,
			Mode:   int64(before.Mode & 0o7777),
			Format: tar.FormatPAX,
		}
		switch before.Mode & unix.S_IFMT {
		case unix.S_IFLNK:
			target, err := readlinkAt(dirFD, name)
			if err != nil {
				return err
			}
			var after unix.Stat_t
			if err := unix.Fstatat(dirFD, name, &after, unix.AT_SYMLINK_NOFOLLOW); err != nil {
				return err
			}
			if identityOf(&before) != identityOf(&after) || versionOf(&before) != versionOf(&after) {
				return &ArchiveError{Msg: "template source changed during snapshot"}
			}
			hdr.Typeflag = tar.TypeSymlink
			hdr.Linkname = target
			if err := tw.WriteHeader(hdr); err != nil {
				return err
			}

		case unix.S_IFDIR:
			childFD, err := unix.Openat(dirFD, name, dirFlags, 0)
			if err != nil {
				return err
			}
			var opened unix.Stat_t
			if err := unix.Fstat(childFD, &opened); err != nil {
				_ = unix.Close(childFD)
				return err
			}
			if identityOf(&before) != identityOf(&opened) {
				_ = unix.Close(childFD)
				return &ArchiveError{Msg: "template source changed during snapshot"}
			}
			hdr.Typeflag = tar.TypeDir
			if err := tw.WriteHeader(hdr); err != nil {
				_ = unix.Close(childFD)
				return err
			}
			err = s.walk(childFD, arcname, depth+1, tw)
			_ = unix.Close(childFD)
			if err != nil {
				return err
			}

		case unix.S_IFREG:
			s.sourceBytes += before.Size
			if s.sourceBytes > s.limits.MaxSourceBytes {
				return &ArchiveError{Msg: "template snapshot exceeded its source byte limit"}
			}
			fd, err := unix.Openat(dirFD, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
			if err != nil {
				return err
			}
			var opened unix.Stat_t
			if err := unix.Fstat(fd, &opened); err != nil {
				_ = unix.Close(fd)
				return err
			}
			if identityOf(&before) != identityOf(&opened) || versionOf(&before) != versionOf(&opened) {
				_ = unix.Close(fd)
				return &ArchiveError{Msg: "template source changed during snapshot"}
			}
			hdr.Typeflag = tar.TypeReg
			hdr.Size = opened.Size
			if err := tw.WriteHeader(hdr); err != nil {
				_ = unix.Close(fd)
				return err
			}
			rf := os.NewFile(uintptr(fd), name)
			_, copyErr := io.CopyN(tw, &snapshotReader{r: rf, checkpoint: s.checkpoint}, opened.Size)
			var afterRead unix.Stat_t
			statErr := unix.Fstat(fd, &afterRead)
			_ = rf.Close()
			if copyErr != nil {
				return copyErr
			}
			if statErr != nil {
				return statErr
			}
			if versionOf(&opened) != versionOf(&afterRead) {
				return &ArchiveError{Msg: "template source changed during snapshot"}
			}

		default:
			return &ArchiveError{Msg: "template source contains an unsupported special file"}
		}
	}
	return nil
}

func readlinkAt(dirFD int, name string) (string, error) {
	size := 256
	for {
		buf := make([]byte, size)
		n, err := unix.Readlinkat(dirFD, name, buf)
		if err != nil {
			return "", err
		}
		if n < size {
			return string(buf[:n]), nil
		}
		size *= 2
		if size > 65536 {
			return "", errors.New("symlink target too long")
		}
	}
}
