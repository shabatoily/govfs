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

type transferTestSource struct {
	vfs.VFS
	deleteErr error
	change    bool
	reads     int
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
	if s.change && s.reads > 1 {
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
