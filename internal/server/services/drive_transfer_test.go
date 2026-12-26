package services

import (
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"uuid"

	vfs "github.com/shabatoily/govfs"
	"github.com/shabatoily/govfs/internal/config"
	"github.com/shabatoily/govfs/pkg/drivers"
	"github.com/stretchr/testify/require"
)

func TestTransferFileAcrossEngines(t *testing.T) {
	path, cfg := catalogConfig(t)
	require.NoError(t, InitializeCatalog(path, cfg, config.AdminConfig{Username: "admin", Password: "password"}))
	users, err := OpenUserStore(path, cfg)
	require.NoError(t, err)
	defer users.Close()
	admin, err := users.ByUsername("admin")
	require.NoError(t, err)
	manager := NewDriveManager(DriveManagerConfig{Catalog: &users.Drives})
	defer manager.Close()
	drives := make([]DriveSelection, 0, len(cfg.AllowedDrivers))
	defer func() {
		for _, selection := range drives {
			selection.Release()
		}
	}()
	for _, kind := range cfg.AllowedDrivers {
		var d Drive
		if kind == cfg.DefaultDriver {
			d, err = users.Drives.Default(admin.ID)
		} else {
			d, err = users.Drives.Create(admin.ID, string(kind), kind)
		}
		require.NoError(t, err)
		selection, err := manager.AcquireSelected(admin.ID, d.ID)
		require.NoError(t, err)
		drives = append(drives, selection)
	}
	for i, src := range drives {
		dst := drives[(i+1)%len(drives)]
		meta, err := src.FileSystem().Create("/original", strings.NewReader("전송 내용"))
		require.NoError(t, err)
		_, err = src.FileSystem().WriteComments(meta.ID, "설명")
		require.NoError(t, err)
		_, err = dst.FileSystem().Create("/existing", strings.NewReader("보존"))
		require.NoError(t, err)
		_, err = src.TransferFile(t.Context(), dst, FileTransfer{ID: meta.ID, Path: "/existing", Move: true})
		require.ErrorIs(t, err, vfs.ErrAlreadyExists)
		copied, err := src.TransferFile(t.Context(), dst, FileTransfer{ID: meta.ID, Path: "/copied"})
		require.NoError(t, err)
		require.False(t, copied.SourceRemoved)
		require.NotEqual(t, meta.ID, copied.Destination.ID)
		require.Equal(t, "설명", copied.Destination.Comments)
		f, err := dst.VFS.Open(copied.Destination.ID)
		require.NoError(t, err)
		content, err := io.ReadAll(f)
		require.NoError(t, err)
		require.NoError(t, f.Close())
		require.Equal(t, "전송 내용", string(content))
		moved, err := src.TransferFile(t.Context(), dst, FileTransfer{ID: meta.ID, Path: "/moved", Move: true})
		require.NoError(t, err)
		require.True(t, moved.SourceRemoved)
		_, err = src.VFS.Stat(meta.ID)
		require.ErrorIs(t, err, vfs.ErrNotFound)
	}
}

func TestTransferDirectoryAcrossEngines(t *testing.T) {
	path, cfg := catalogConfig(t)
	require.NoError(t, InitializeCatalog(path, cfg, config.AdminConfig{Username: "admin", Password: "password"}))
	users, err := OpenUserStore(path, cfg)
	require.NoError(t, err)
	defer users.Close()
	admin, err := users.ByUsername("admin")
	require.NoError(t, err)
	manager := NewDriveManager(DriveManagerConfig{Catalog: &users.Drives})
	defer manager.Close()
	drives := make([]DriveSelection, 0, len(cfg.AllowedDrivers))
	defer func() {
		for _, selection := range drives {
			selection.Release()
		}
	}()
	for _, kind := range cfg.AllowedDrivers {
		var d Drive
		if kind == cfg.DefaultDriver {
			d, err = users.Drives.Default(admin.ID)
		} else {
			d, err = users.Drives.Create(admin.ID, string(kind), kind)
		}
		require.NoError(t, err)
		selection, err := manager.AcquireSelected(admin.ID, d.ID)
		require.NoError(t, err)
		drives = append(drives, selection)
	}
	for i, source := range drives {
		destination := drives[(i+1)%len(drives)]
		dir, err := source.FileSystem().Mkdir("/사진")
		require.NoError(t, err)
		_, err = source.FileSystem().WriteComments(dir.ID, "앨범 설명")
		require.NoError(t, err)
		empty, err := source.FileSystem().Mkdir("/사진/빈 폴더")
		require.NoError(t, err)
		_, err = source.FileSystem().WriteComments(empty.ID, "빈 폴더 설명")
		require.NoError(t, err)
		file, err := source.FileSystem().Create("/사진/여행.txt", strings.NewReader("디렉터리 전송"))
		require.NoError(t, err)
		_, err = source.FileSystem().WriteComments(file.ID, "파일 설명")
		require.NoError(t, err)

		copied, err := source.TransferFile(t.Context(), destination, FileTransfer{ID: dir.ID, Path: "/앨범 복사"})
		require.NoError(t, err)
		require.False(t, copied.SourceRemoved)
		require.Equal(t, "앨범 복사", copied.Destination.Name)
		tree, err := destination.VFS.Tree(copied.Destination.Path)
		require.NoError(t, err)
		require.Len(t, tree.Children, 2)
		require.Equal(t, "앨범 설명", tree.Meta.Comments)
		var copiedFile *vfs.TreeNode
		var copiedEmpty *vfs.TreeNode
		for _, child := range tree.Children {
			if child.Meta.IsDir {
				copiedEmpty = child
			} else {
				copiedFile = child
			}
		}
		require.NotNil(t, copiedEmpty)
		require.Empty(t, copiedEmpty.Children)
		require.Equal(t, "빈 폴더 설명", copiedEmpty.Meta.Comments)
		require.NotNil(t, copiedFile)
		require.Equal(t, "파일 설명", copiedFile.Meta.Comments)
		stream, err := destination.VFS.Open(copiedFile.Meta.ID)
		require.NoError(t, err)
		content, err := io.ReadAll(stream)
		require.NoError(t, err)
		require.NoError(t, stream.Close())
		require.Equal(t, "디렉터리 전송", string(content))

		moved, err := source.TransferFile(t.Context(), destination, FileTransfer{ID: dir.ID, Path: "/앨범 이동", Move: true})
		require.NoError(t, err)
		require.True(t, moved.SourceRemoved)
		_, err = source.VFS.Stat(dir.ID)
		require.ErrorIs(t, err, vfs.ErrNotFound)
	}
}

type transferTestSource struct {
	vfs.VFS
	deleteErr   error
	change      bool
	changeAfter int
	reads       int
}

func (s *transferTestSource) Delete(id uuid.UUID) error {
	if s.deleteErr != nil {
		return s.deleteErr
	}
	return s.VFS.Delete(id)
}

func (s *transferTestSource) Stat(id uuid.UUID) (vfs.Meta, error) {
	meta, err := s.VFS.Stat(id)
	s.reads++
	changeAfter := s.changeAfter
	if changeAfter == 0 {
		changeAfter = 1
	}
	if s.change && s.reads > changeAfter {
		meta.Comments = "changed"
	}
	return meta, err
}

func TestTransferPreservesSourceOnFailure(t *testing.T) {
	_, cfg := catalogConfig(t)
	cfg.Driver.Type = drivers.DriverTypeBBolt
	cfg.Driver.BBolt.Path = t.TempDir() + "/source.db"
	source, err := drivers.New(&cfg.Driver)
	require.NoError(t, err)
	defer source.Close()
	cfg.Driver.BBolt.Path = t.TempDir() + "/target.db"
	target, err := drivers.New(&cfg.Driver)
	require.NoError(t, err)
	defer target.Close()
	m, err := source.Create("/original", strings.NewReader("source"))
	require.NoError(t, err)
	controlled := &transferTestSource{VFS: source, change: true}
	src := DriveSelection{ID: uuid.NewV4(), VFS: controlled, mutations: new(sync.Mutex)}
	dst := DriveSelection{ID: uuid.NewV4(), VFS: target, mutations: new(sync.Mutex)}
	req := FileTransfer{ID: m.ID, Path: "/target", Move: true}
	_, err = src.TransferFile(t.Context(), dst, req)
	require.ErrorIs(t, err, ErrSourceChanged)
	entries, err := target.List("/")
	require.NoError(t, err)
	require.Empty(t, entries)
	controlled.change = false
	controlled.deleteErr = errors.New("delete failed")
	result, err := src.TransferFile(t.Context(), dst, req)
	require.NoError(t, err)
	require.False(t, result.SourceRemoved)
	require.NotEmpty(t, result.Warning)
	_, err = source.Stat(m.ID)
	require.NoError(t, err)
	_, err = target.Stat(result.Destination.ID)
	require.NoError(t, err)
}

func TestRecoverPublishedTransfer(t *testing.T) {
	path, cfg := catalogConfig(t)
	require.NoError(t, InitializeCatalog(path, cfg, config.AdminConfig{Username: "admin", Password: "password"}))
	users, err := OpenUserStore(path, cfg)
	require.NoError(t, err)
	defer users.Close()
	admin, err := users.ByUsername("admin")
	require.NoError(t, err)
	defaultDrive, err := users.Drives.Default(admin.ID)
	require.NoError(t, err)
	targetDrive, err := users.Drives.Create(admin.ID, "target", drivers.DriverTypeLocalStorage)
	require.NoError(t, err)
	manager := NewDriveManager(DriveManagerConfig{Catalog: &users.Drives})
	source, err := manager.AcquireSelected(admin.ID, defaultDrive.ID)
	require.NoError(t, err)
	destination, err := manager.AcquireSelected(admin.ID, targetDrive.ID)
	require.NoError(t, err)
	meta, err := source.FileSystem().Create("/source", strings.NewReader("recover me"))
	require.NoError(t, err)
	source.VFS = &transferTestSource{VFS: source.VFS, deleteErr: errors.New("temporary delete failure")}
	result, err := source.TransferFile(t.Context(), destination, FileTransfer{ID: meta.ID, Path: "/destination", Move: true})
	require.NoError(t, err)
	require.False(t, result.SourceRemoved)
	require.NotEmpty(t, result.TransferID)
	require.NotEmpty(t, result.Warning)
	pendingTransfers, err := manager.PendingTransfers()
	require.NoError(t, err)
	require.Len(t, pendingTransfers, 1)
	require.Equal(t, result.TransferID, pendingTransfers[0].ID)
	require.Equal(t, "published", pendingTransfers[0].State)
	source.Release()
	destination.Release()
	require.NoError(t, manager.Close())

	manager = NewDriveManager(DriveManagerConfig{Catalog: &users.Drives})
	defer manager.Close()
	require.NoError(t, manager.RecoverTransfer(t.Context(), result.TransferID))
	source, err = manager.AcquireSelected(admin.ID, defaultDrive.ID)
	require.NoError(t, err)
	defer source.Release()
	destination, err = manager.AcquireSelected(admin.ID, targetDrive.ID)
	require.NoError(t, err)
	defer destination.Release()
	_, err = source.VFS.Stat(meta.ID)
	require.ErrorIs(t, err, vfs.ErrNotFound)
	destinationMeta, err := destination.VFS.StatByPath("/destination")
	require.NoError(t, err)
	require.NotEqual(t, uuid.Nil(), destinationMeta.ID)
	pending, err := manager.transfers.Pending()
	require.NoError(t, err)
	require.Empty(t, pending)
}

func TestAcknowledgeAttentionTransferKeepsBothCopies(t *testing.T) {
	path, cfg := catalogConfig(t)
	require.NoError(t, InitializeCatalog(path, cfg, config.AdminConfig{Username: "admin", Password: "password"}))
	users, err := OpenUserStore(path, cfg)
	require.NoError(t, err)
	defer users.Close()
	admin, err := users.ByUsername("admin")
	require.NoError(t, err)
	sourceDrive, err := users.Drives.Default(admin.ID)
	require.NoError(t, err)
	targetDrive, err := users.Drives.Create(admin.ID, "target", drivers.DriverTypeLocalStorage)
	require.NoError(t, err)
	manager := NewDriveManager(DriveManagerConfig{Catalog: &users.Drives})
	defer manager.Close()
	source, err := manager.AcquireSelected(admin.ID, sourceDrive.ID)
	require.NoError(t, err)
	defer source.Release()
	destination, err := manager.AcquireSelected(admin.ID, targetDrive.ID)
	require.NoError(t, err)
	defer destination.Release()
	meta, err := source.FileSystem().Create("/source", strings.NewReader("keep both"))
	require.NoError(t, err)
	source.VFS = &transferTestSource{VFS: source.VFS, change: true, changeAfter: 3}
	result, err := source.TransferFile(t.Context(), destination, FileTransfer{ID: meta.ID, Path: "/destination", Move: true})
	require.NoError(t, err)
	require.False(t, result.SourceRemoved)
	require.Contains(t, result.Warning, "source changed")
	pending, err := manager.PendingTransfers()
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.Equal(t, "needs-attention", pending[0].State)

	require.NoError(t, manager.AcknowledgeTransfer(result.TransferID))
	pending, err = manager.PendingTransfers()
	require.NoError(t, err)
	require.Empty(t, pending)
	_, err = source.VFS.Stat(meta.ID)
	require.NoError(t, err)
	_, err = destination.VFS.StatByPath("/destination")
	require.NoError(t, err)
}
