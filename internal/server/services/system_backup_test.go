package services

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"testing"
	"uuid"

	"github.com/shabatoily/govfs/internal/config"
	"github.com/shabatoily/govfs/pkg/drivers"
	"github.com/stretchr/testify/require"
)

var testBackupPassword = []byte("backup-password-123")

func TestSystemBackupRestore(t *testing.T) {
	systemPath, cfg := catalogConfig(t)
	require.NoError(t, InitializeCatalog(systemPath, cfg, config.AdminConfig{Username: "admin", Password: "password"}))
	users, err := OpenUserStore(systemPath, cfg)
	require.NoError(t, err)
	admin, err := users.Authenticate("admin", "password")
	require.NoError(t, err)
	first, err := users.Drives.Default(admin.ID)
	require.NoError(t, err)
	second, err := users.Drives.Create(admin.ID, "local", drivers.DriverTypeLocalStorage)
	require.NoError(t, err)
	third, err := users.Drives.Create(admin.ID, "badger", drivers.DriverTypeBadger)
	require.NoError(t, err)
	manager := NewDriveManager(DriveManagerConfig{Catalog: &users.Drives})
	for _, item := range []struct {
		drive Drive
		path  string
		data  string
	}{{first, "/first.txt", "bolt data"}, {second, "/second.txt", "local data"}, {third, "/third.txt", "badger data"}} {
		selection, err := manager.AcquireSelected(admin.ID, item.drive.ID)
		require.NoError(t, err)
		_, err = selection.FileSystem().Create(item.path, bytes.NewBufferString(item.data))
		require.NoError(t, err)
		selection.Release()
	}
	require.NoError(t, manager.Close())
	require.NoError(t, users.Close())

	archive := filepath.Join(t.TempDir(), "complete.tar.gz")
	require.NoError(t, CreateSystemBackup(&config.Config{System: config.SystemConfig{Path: systemPath}, VFS: cfg}, archive, testBackupPassword))
	archiveData, err := os.ReadFile(archive)
	require.NoError(t, err)
	require.NotEmpty(t, archiveData)
	archiveData[len(archiveData)/2] ^= 0xff
	corrupt := filepath.Join(t.TempDir(), "corrupt.tar.gz")
	require.NoError(t, os.WriteFile(corrupt, archiveData, 0o600))
	require.FileExists(t, archive)
	info, err := os.Stat(archive)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	restoreRoot := t.TempDir()
	restoreCfg := cfg
	restoreCfg.Driver.BBolt.Path = filepath.Join(restoreRoot, "bolt")
	restoreCfg.Driver.Badger.Path = filepath.Join(restoreRoot, "badger")
	restoreCfg.Driver.LocalStorage.Path = filepath.Join(restoreRoot, "local")
	restoredSystem := filepath.Join(restoreRoot, "system")
	require.NoError(t, RestoreSystemBackup(&config.Config{
		System: config.SystemConfig{Path: restoredSystem}, VFS: restoreCfg,
	}, archive, testBackupPassword))

	restored, err := OpenUserStore(restoredSystem, restoreCfg)
	require.NoError(t, err)
	defer restored.Close()
	restoredAdmin, err := restored.Authenticate("admin", "password")
	require.NoError(t, err)
	require.Equal(t, admin.ID, restoredAdmin.ID)
	for _, item := range []struct {
		id   uuid.UUID
		path string
		want string
	}{{first.ID, "/first.txt", "bolt data"}, {second.ID, "/second.txt", "local data"}, {third.ID, "/third.txt", "badger data"}} {
		drive, err := restored.Drives.Get(restoredAdmin.ID, item.id)
		require.NoError(t, err)
		fs, err := restored.Drives.Open(drive)
		require.NoError(t, err)
		meta, err := fs.StatByPath(item.path)
		require.NoError(t, err)
		file, err := fs.Open(meta.ID)
		require.NoError(t, err)
		data, err := io.ReadAll(file)
		require.NoError(t, err)
		require.NoError(t, file.Close())
		require.Equal(t, item.want, string(data))
		require.NoError(t, fs.Close())
	}
	corruptRoot := t.TempDir()
	corruptCfg := cfg
	corruptCfg.Driver.BBolt.Path = filepath.Join(corruptRoot, "bolt")
	corruptCfg.Driver.Badger.Path = filepath.Join(corruptRoot, "badger")
	corruptCfg.Driver.LocalStorage.Path = filepath.Join(corruptRoot, "local")
	corruptSystemPath := filepath.Join(corruptRoot, "system")
	require.Error(t, RestoreSystemBackup(&config.Config{
		System: config.SystemConfig{Path: corruptSystemPath}, VFS: corruptCfg,
	}, corrupt, testBackupPassword))
	_, err = os.Stat(corruptSystemPath)
	require.ErrorIs(t, err, os.ErrNotExist)
	wrongPasswordSystemPath := filepath.Join(corruptRoot, "wrong-password-system")
	require.Error(t, RestoreSystemBackup(&config.Config{
		System: config.SystemConfig{Path: wrongPasswordSystemPath}, VFS: corruptCfg,
	}, archive, []byte("incorrect-backup-password")))
	_, err = os.Stat(wrongPasswordSystemPath)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestSystemBackupRequiresOfflineCatalogAndFreshRestoreTargets(t *testing.T) {
	systemPath, cfg := catalogConfig(t)
	require.NoError(t, InitializeCatalog(systemPath, cfg, config.AdminConfig{Username: "admin", Password: "password"}))
	users, err := OpenUserStore(systemPath, cfg)
	require.NoError(t, err)
	archive := filepath.Join(t.TempDir(), "busy.tar.gz")
	require.Error(t, CreateSystemBackup(&config.Config{System: config.SystemConfig{Path: systemPath}, VFS: cfg}, archive, testBackupPassword))
	require.NoError(t, users.Close())
	require.NoError(t, CreateSystemBackup(&config.Config{System: config.SystemConfig{Path: systemPath}, VFS: cfg}, archive, testBackupPassword))

	restoreRoot := t.TempDir()
	restoreCfg := cfg
	restoreCfg.Driver.BBolt.Path = filepath.Join(restoreRoot, "bolt")
	restoreCfg.Driver.Badger.Path = filepath.Join(restoreRoot, "badger")
	restoreCfg.Driver.LocalStorage.Path = filepath.Join(restoreRoot, "local")
	restoreSystemPath := filepath.Join(restoreRoot, "system")
	require.NoError(t, os.Mkdir(restoreSystemPath, 0o700))
	require.Error(t, RestoreSystemBackup(&config.Config{System: config.SystemConfig{Path: restoreSystemPath}, VFS: restoreCfg}, archive, testBackupPassword))
	require.DirExists(t, restoreSystemPath)
	entries, err := os.ReadDir(restoreSystemPath)
	require.NoError(t, err)
	require.Empty(t, entries)
}
