package services

import (
	"bytes"
	"io"
	"path/filepath"
	"testing"

	"github.com/shabatoily/govfs/internal/config"
	"github.com/shabatoily/govfs/pkg/drivers"
	"github.com/stretchr/testify/require"
)

func TestDriveAndUserQuotas(t *testing.T) {
	path, cfg := catalogConfig(t)
	cfg.MaxBytesPerDrive = 5
	cfg.MaxBytesPerUser = 7
	require.NoError(t, InitializeCatalog(path, cfg, config.AdminConfig{Username: "admin", Password: "password"}))
	users, err := OpenUserStore(path, cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = users.Close() })
	admin, err := users.Authenticate("admin", "password")
	require.NoError(t, err)
	drive1, err := users.Drives.Default(admin.ID)
	require.NoError(t, err)
	drive2, err := users.Drives.Create(admin.ID, "second", drivers.DriverTypeLocalStorage)
	require.NoError(t, err)
	manager := NewDriveManager(DriveManagerConfig{Catalog: &users.Drives})
	t.Cleanup(func() { _ = manager.Close() })

	first, err := manager.AcquireSelected(admin.ID, drive1.ID)
	require.NoError(t, err)
	defer first.Release()
	second, err := manager.AcquireSelected(admin.ID, drive2.ID)
	require.NoError(t, err)
	defer second.Release()

	original, err := first.FileSystem().Create("/original", bytes.NewBufferString("four"))
	require.NoError(t, err)
	_, err = first.FileSystem().Write(original.ID, bytes.NewBufferString("sixsix"))
	require.ErrorIs(t, err, ErrQuotaExceeded)
	file, err := first.VFS.Open(original.ID)
	require.NoError(t, err)
	content := file
	data, err := io.ReadAll(content)
	require.NoError(t, err)
	require.Equal(t, "four", string(data))

	_, err = second.FileSystem().Create("/three", bytes.NewBufferString("123"))
	require.NoError(t, err)
	_, err = second.FileSystem().Create("/over-user", bytes.NewBufferString("1"))
	require.ErrorIs(t, err, ErrQuotaExceeded)
	stats, _, err := manager.DriveStats(admin.ID, drive2.ID)
	require.NoError(t, err)
	require.EqualValues(t, 5, stats.DriveLimitBytes)
	require.EqualValues(t, 2, stats.DriveRemainingBytes)
	require.EqualValues(t, 7, stats.UserLimitBytes)
	require.Zero(t, stats.UserRemainingBytes)

	require.NoError(t, first.FileSystem().Delete(original.ID))
	_, err = second.FileSystem().Create("/two", bytes.NewBufferString("12"))
	require.NoError(t, err)
}

func TestQuotaRestoreRejectsOversizedBackup(t *testing.T) {
	path, cfg := catalogConfig(t)
	cfg.MaxBytesPerDrive = 3
	require.NoError(t, InitializeCatalog(path, cfg, config.AdminConfig{Username: "admin", Password: "password"}))
	users, err := OpenUserStore(path, cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = users.Close() })
	admin, err := users.Authenticate("admin", "password")
	require.NoError(t, err)
	drive, err := users.Drives.Default(admin.ID)
	require.NoError(t, err)
	manager := NewDriveManager(DriveManagerConfig{Catalog: &users.Drives})
	t.Cleanup(func() { _ = manager.Close() })
	selection, err := manager.AcquireSelected(admin.ID, drive.ID)
	require.NoError(t, err)
	defer selection.Release()

	sourceRoot := t.TempDir()
	sourceCfg := cfg.Driver
	sourceCfg.BBolt.Path = filepath.Join(sourceRoot, "source.db")
	sourceCfg.Type = drivers.DriverTypeBBolt
	source, err := drivers.New(&sourceCfg)
	require.NoError(t, err)
	_, err = source.Create("/large", bytes.NewBufferString("four"))
	require.NoError(t, err)
	var backup bytes.Buffer
	_, err = source.Backup(&backup, 0)
	require.NoError(t, err)
	require.NoError(t, source.Close())

	err = selection.FileSystem().Load(bytes.NewReader(backup.Bytes()), 0)
	require.ErrorIs(t, err, ErrQuotaExceeded)
	_, err = selection.VFS.StatByPath("/large")
	require.Error(t, err)
}
