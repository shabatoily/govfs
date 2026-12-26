package services

import (
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sync"
	"uuid"

	vfs "github.com/shabatoily/govfs"
	"github.com/shabatoily/govfs/pkg/drivers"
)

var ErrQuotaExceeded = errors.New("storage quota exceeded")

type driveQuota struct {
	manager          *DriveManager
	owner            uuid.UUID
	driveID          uuid.UUID
	lock             *sync.Mutex
	maxBytesPerDrive int64
	maxBytesPerUser  int64
}

func (q *driveQuota) maxContentSize(replaced int64) (int64, error) {
	if q == nil || q.maxBytesPerDrive == 0 && q.maxBytesPerUser == 0 {
		return math.MaxInt64, nil
	}
	driveUsed, userUsed, err := q.manager.userDriveUsage(q.owner, q.driveID)
	if err != nil {
		return 0, err
	}
	available := int64(math.MaxInt64)
	if q.maxBytesPerDrive > 0 {
		available = min(available, q.maxBytesPerDrive-driveUsed+replaced)
	}
	if q.maxBytesPerUser > 0 {
		available = min(available, q.maxBytesPerUser-userUsed+replaced)
	}
	return max(available, 0), nil
}

func (q *driveQuota) checkAdd(size, replaced int64) error {
	available, err := q.maxContentSize(replaced)
	if err != nil {
		return err
	}
	if size > available {
		return ErrQuotaExceeded
	}
	return nil
}

func (q *driveQuota) checkDriveAdd(size, replaced int64) error {
	if q == nil || q.maxBytesPerDrive == 0 {
		return nil
	}
	driveUsed, _, err := q.manager.userDriveUsage(q.owner, q.driveID)
	if err != nil {
		return err
	}
	if size > max(q.maxBytesPerDrive-driveUsed+replaced, 0) {
		return ErrQuotaExceeded
	}
	return nil
}

type quotaReader struct {
	reader   io.Reader
	limit    int64
	read     int64
	exceeded bool
}

func (r *quotaReader) Read(p []byte) (int, error) {
	if r.read > r.limit {
		r.exceeded = true
		return 0, ErrQuotaExceeded
	}
	remaining := r.limit - r.read
	if remaining < int64(len(p)) && remaining < math.MaxInt64 {
		p = p[:remaining+1]
	}
	n, err := r.reader.Read(p)
	r.read += int64(n)
	if r.read > r.limit {
		r.exceeded = true
		return n, ErrQuotaExceeded
	}
	return n, err
}

func (s *driveFileSystem) createWithQuota(name string, reader io.Reader) (vfs.Meta, error) {
	if s.quota == nil {
		return s.VFS.Create(name, reader)
	}
	limit, err := s.quota.maxContentSize(0)
	if err != nil {
		return vfs.Meta{}, err
	}
	limited := &quotaReader{reader: reader, limit: limit}
	meta, err := s.VFS.Create(name, limited)
	if limited.exceeded {
		return vfs.Meta{}, errors.Join(ErrQuotaExceeded, deleteByPath(s.VFS, name))
	}
	return meta, err
}

func (s *driveFileSystem) writeWithQuota(id uuid.UUID, reader io.Reader) (vfs.Meta, error) {
	if s.quota == nil {
		return s.VFS.Write(id, reader)
	}
	current, err := s.Stat(id)
	if err != nil {
		return vfs.Meta{}, err
	}
	limit, err := s.quota.maxContentSize(current.Size)
	if err != nil {
		return vfs.Meta{}, err
	}
	limited := &quotaReader{reader: reader, limit: limit}
	meta, err := s.VFS.Write(id, limited)
	if limited.exceeded {
		return vfs.Meta{}, ErrQuotaExceeded
	}
	return meta, err
}

func (s *driveFileSystem) copyWithQuota(id uuid.UUID, name string, replace ...uuid.UUID) (vfs.Meta, error) {
	if s.quota == nil {
		return s.VFS.Copy(id, name, replace...)
	}
	sourceSize, err := contentSize(s.VFS, id)
	if err != nil {
		return vfs.Meta{}, err
	}
	var replaced int64
	if len(replace) > 0 && replace[0] != uuid.Nil() {
		replaced, err = contentSize(s.VFS, replace[0])
		if err != nil {
			return vfs.Meta{}, err
		}
	}
	if err := s.quota.checkAdd(sourceSize, replaced); err != nil {
		return vfs.Meta{}, err
	}
	return s.VFS.Copy(id, name, replace...)
}

func (s *driveFileSystem) loadWithQuota(reader io.Reader, maxWrites int) error {
	if s.quota == nil {
		return s.VFS.Load(reader, maxWrites)
	}
	input, err := spoolQuotaBackup(reader)
	if err != nil {
		return err
	}
	defer os.Remove(input.Name())
	if _, err := input.Seek(0, io.SeekStart); err != nil {
		return err
	}

	current, err := os.CreateTemp("", "govfs-quota-current-*.bak")
	if err != nil {
		return err
	}
	currentPath := current.Name()
	defer os.Remove(currentPath)
	if _, err := s.Backup(current, 0); err != nil {
		_ = current.Close()
		return err
	}
	if err := errors.Join(current.Sync(), current.Close()); err != nil {
		return err
	}

	drive, err := s.quota.manager.catalog.Get(s.quota.owner, s.quota.driveID)
	if err != nil {
		return err
	}
	previewSize, err := previewQuotaSize(drive.Driver, s.quota.manager.catalog.cfg.Driver, currentPath, input, maxWrites)
	if err != nil {
		return err
	}
	driveUsed, userUsed, err := s.quota.manager.userDriveUsage(s.quota.owner, s.quota.driveID)
	if err != nil {
		return err
	}
	if s.quota.maxBytesPerDrive > 0 && previewSize > s.quota.maxBytesPerDrive ||
		s.quota.maxBytesPerUser > 0 && userUsed-driveUsed+previewSize > s.quota.maxBytesPerUser {
		return ErrQuotaExceeded
	}
	if _, err := input.Seek(0, io.SeekStart); err != nil {
		return err
	}
	return s.VFS.Load(input, maxWrites)
}

func previewQuotaSize(kind drivers.DriverType, cfg drivers.Config, currentPath string, input *os.File, maxWrites int) (int64, error) {
	root, err := os.MkdirTemp("", "govfs-quota-preview-")
	if err != nil {
		return 0, err
	}
	defer os.RemoveAll(root)
	preview, err := newQuotaPreviewVFS(kind, cfg, root)
	if err != nil {
		return 0, err
	}
	defer preview.Close()
	current, err := os.Open(currentPath)
	if err != nil {
		return 0, err
	}
	if err := preview.Load(current, 0); err != nil {
		return 0, errors.Join(err, current.Close())
	}
	if err := current.Close(); err != nil {
		return 0, err
	}
	if err := preview.Load(input, maxWrites); err != nil {
		return 0, err
	}
	return contentSizeAtRoot(preview)
}

func spoolQuotaBackup(reader io.Reader) (*os.File, error) {
	file, err := os.CreateTemp("", "govfs-quota-input-*.bak")
	if err != nil {
		return nil, err
	}
	if _, err := io.Copy(file, reader); err != nil {
		return nil, errors.Join(err, file.Close(), os.Remove(file.Name()))
	}
	if err := errors.Join(file.Sync(), file.Close()); err != nil {
		return nil, errors.Join(err, os.Remove(file.Name()))
	}
	return os.Open(file.Name())
}

func newQuotaPreviewVFS(kind drivers.DriverType, cfg drivers.Config, root string) (vfs.VFS, error) {
	cfg.Type = kind
	switch kind {
	case drivers.DriverTypeBBolt:
		cfg.BBolt.Path = filepath.Join(root, "drive.db")
	case drivers.DriverTypeBadger:
		cfg.Badger.Path = root
		cfg.Badger.EncryptKey = nil
	case drivers.DriverTypeLocalStorage:
		cfg.LocalStorage.Path = root
	default:
		return nil, fmt.Errorf("unsupported driver for quota preview: %s", kind)
	}
	return drivers.New(&cfg)
}

func contentSize(fs vfs.VFS, id uuid.UUID) (int64, error) {
	meta, err := fs.Stat(id)
	if err != nil {
		return 0, err
	}
	if !meta.IsDir {
		return meta.Size, nil
	}
	tree, err := fs.Tree(meta.Path)
	if err != nil {
		return 0, err
	}
	var size int64
	for node := range tree.Walk() {
		if !node.Meta.IsDir {
			size += node.Meta.Size
		}
	}
	return size, nil
}

func contentSizeAtRoot(fs vfs.VFS) (int64, error) {
	tree, err := fs.Tree(vfs.Root)
	if err != nil {
		return 0, err
	}
	var size int64
	for node := range tree.Walk() {
		if node.Meta.Path != vfs.Root && !node.Meta.IsDir {
			size += node.Meta.Size
		}
	}
	return size, nil
}

func (m *DriveManager) userDriveUsage(owner, driveID uuid.UUID) (int64, int64, error) {
	if m.catalog == nil {
		return 0, 0, nil
	}
	drives, err := m.catalog.List(owner)
	if err != nil {
		return 0, 0, err
	}
	var driveUsed, userUsed int64
	found := false
	for _, drive := range drives {
		stats, _, err := m.driveStatsRaw(owner, drive.ID)
		if err != nil {
			return 0, 0, err
		}
		userUsed += stats.Size
		if drive.ID == driveID {
			driveUsed = stats.Size
			found = true
		}
	}
	if !found {
		return 0, 0, ErrNotFound
	}
	return driveUsed, userUsed, nil
}
