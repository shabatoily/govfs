package main

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/shabatoily/govfs/internal/server/services"
	"github.com/shabatoily/govfs/pkg/drivers"
	"golang.org/x/sys/unix"
)

const privateDirMode = 0o700

type copyOptions struct {
	enabled        bool
	source, target string
}

func (o copyOptions) validate(source, catalog string) error {
	if !o.enabled {
		if o.source != "" || o.target != "" {
			return errors.New("storage roots require -copy")
		}
		return nil
	}
	if o.source == "" || o.target == "" {
		return errors.New("-copy requires -source-root and -target-root")
	}
	if _, err := os.Lstat(o.target); err == nil {
		return errors.New("target root already exists")
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(o.target))
	if err != nil {
		return fmt.Errorf("target parent: %w", err)
	}
	roots := []string{filepath.Join(parent, filepath.Base(o.target)), o.source, source, catalog}
	for i, path := range roots {
		abs, err := filepath.Abs(path)
		if err != nil {
			return err
		}
		if i > 0 {
			abs, err = filepath.EvalSymlinks(abs)
			if err != nil {
				return err
			}
		}
		for _, prev := range roots[:i] {
			if within(prev, abs) || within(abs, prev) {
				return fmt.Errorf("overlapping storage paths: %s and %s", prev, abs)
			}
		}
		roots[i] = abs
	}
	return nil
}

func within(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && filepath.IsLocal(rel)
}

type entry struct {
	src, dst string
	size     int64
	dir      bool
}

// 디렉터리까지 기록해 빈 폴더를 보존하고, 링크와 일반 파일이 아닌 항목은 복사하지 않는다.
func inventory(root *os.Root, drives []services.Drive) ([]entry, int64, error) {
	var files []entry
	var size int64
	for _, d := range drives {
		name := d.UserID.String()
		dst := filepath.Join(name, d.ID.String())
		bolt := d.Driver == drivers.DriverTypeBBolt
		if bolt {
			name += ".db"
			dst = filepath.Join(dst, "drive.db")
		}
		err := fs.WalkDir(root.FS(), name, func(path string, f fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			info, err := f.Info()
			if err != nil {
				return err
			}
			if !info.IsDir() && !info.Mode().IsRegular() {
				return fmt.Errorf("unsupported file or link: %s", path)
			}
			if path == name && info.IsDir() == bolt {
				return fmt.Errorf("unexpected storage type: %s", name)
			}
			rel, err := filepath.Rel(name, path)
			if err != nil {
				return err
			}
			files = append(files, entry{path, filepath.Join(dst, rel), info.Size(), info.IsDir()})
			if !info.IsDir() {
				size += info.Size()
			}
			return nil
		})
		if err != nil {
			return nil, 0, fmt.Errorf("user %s: %w", d.UserID, err)
		}
	}
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return nil, 0, err
	}
	if len(entries) != len(drives) {
		return nil, 0, errors.New("source root contains unmapped entries")
	}
	return files, size, nil
}

func checkSpace(parent string, need int64) error {
	var stat unix.Statfs_t
	if err := unix.Statfs(parent, &stat); err != nil {
		return err
	}
	if need < 0 || stat.Bsize <= 0 || stat.Bavail*uint64(stat.Bsize) < uint64(need) {
		return fmt.Errorf("insufficient space for %d bytes", need)
	}
	return nil
}

func (o copyOptions) copyDrives(drives []services.Drive) (err error) {
	return o.copyDrivesUsing(drives, func(src, dst *os.Root, file entry) error {
		return file.copy(src, dst)
	})
}

func (o copyOptions) copyDrivesUsing(
	drives []services.Drive,
	copyEntry func(src, dst *os.Root, file entry) error,
) (err error) {
	src, err := os.OpenRoot(o.source)
	if err != nil {
		return err
	}
	defer src.Close()
	files, size, err := inventory(src, drives)
	if err != nil {
		return err
	}
	if err := checkSpace(filepath.Dir(o.target), size); err != nil {
		return err
	}
	// 새로 점유한 루트만 정리한다. 등록 시점에는 모든 저장소가 검증된 상태여야 한다.
	if err := os.Mkdir(o.target, privateDirMode); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, os.RemoveAll(o.target))
		}
	}()
	dst, err := os.OpenRoot(o.target)
	if err != nil {
		return err
	}
	defer dst.Close()
	for _, f := range files {
		if err := copyEntry(src, dst, f); err != nil {
			return fmt.Errorf("copy %s: %w", f.src, err)
		}
	}
	for _, d := range drives {
		v, err := d.Open(driveConfig(d.Driver, o.target))
		if err != nil {
			return fmt.Errorf("open copied drive %s: %w", d.ID, err)
		}
		_, err = contents(v)
		if err := errors.Join(err, v.Close()); err != nil {
			return fmt.Errorf("read copied drive %s: %w", d.ID, err)
		}
	}
	return nil
}

func (f entry) copy(src, dst *os.Root) error {
	if f.dir {
		return dst.MkdirAll(f.dst, privateDirMode)
	}
	if err := dst.MkdirAll(filepath.Dir(f.dst), privateDirMode); err != nil {
		return err
	}
	in, err := src.Open(f.src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := dst.OpenFile(f.dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(out, h), in)
	if err := errors.Join(err, out.Sync(), out.Close()); err != nil {
		return err
	}
	if n != f.size {
		return errors.New("source size changed")
	}
	return f.verify(dst, h.Sum(nil))
}

func (f entry) verify(dst *os.Root, want []byte) error {
	file, err := dst.Open(f.dst)
	if err != nil {
		return err
	}
	defer file.Close()
	h := sha256.New()
	n, err := io.Copy(h, file)
	if err != nil {
		return err
	}
	if n != f.size || !bytes.Equal(h.Sum(nil), want) {
		return errors.New("size or SHA-256 mismatch")
	}
	return nil
}
