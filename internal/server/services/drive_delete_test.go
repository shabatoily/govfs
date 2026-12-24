package services

import (
	"errors"
	"testing"
	"time"
	"uuid"

	"github.com/shabatoily/govfs/internal/config"
	"github.com/shabatoily/govfs/pkg/drivers"
	"github.com/stretchr/testify/require"
)

func TestDeleteWaitsForRelease(t *testing.T) {
	path, cfg := catalogConfig(t)
	require.NoError(t, InitializeCatalog(path, cfg, config.AdminConfig{Username: "admin", Password: "password"}))
	users, err := OpenUserStore(path, cfg)
	require.NoError(t, err)
	defer users.Close()
	admin, err := users.ByUsername("admin")
	require.NoError(t, err)
	manager := NewDriveManager(DriveManagerConfig{Catalog: &users.Drives})
	defer manager.Close()
	for _, kind := range cfg.AllowedDrivers {
		t.Run(string(kind), func(t *testing.T) {
			d, err := users.Drives.Create(admin.ID, "extra", kind)
			require.NoError(t, err)
			_, dir, err := d.storage(cfg.Driver)
			require.NoError(t, err)
			drive, release, err := manager.AcquireDrive(admin.ID, d.ID)
			require.NoError(t, err)
			defer release()
			done := make(chan error, 1)
			go func() { done <- manager.Delete(admin.ID, d.ID) }()
			require.Eventually(t, func() bool {
				_, err := users.Drives.Get(admin.ID, d.ID)
				return errors.Is(err, ErrNotFound)
			}, time.Second, time.Millisecond)
			require.ErrorIs(t, manager.Delete(admin.ID, d.ID), ErrDriveDeleting)
			require.ErrorIs(t, manager.Delete(uuid.NewV4(), d.ID), ErrNotFound)
			_, _, err = manager.AcquireDrive(admin.ID, d.ID)
			require.ErrorIs(t, err, ErrNotFound)
			require.ErrorIs(t, users.Drives.SetDefault(admin.ID, d.ID), ErrNotFound)
			require.ErrorIs(t, users.Drives.Rename(admin.ID, d.ID, "other"), ErrNotFound)
			_, other, err := manager.Acquire(admin.ID)
			require.NoError(t, err)
			other()
			require.NoError(t, manager.CloseDrive(admin.ID))
			_, err = drive.Mkdir("/still-active")
			require.NoError(t, err)
			require.DirExists(t, dir)
			release()
			select {
			case err := <-done:
				require.NoError(t, err)
			case <-time.After(3 * time.Second):
				t.Fatal("delete timed out")
			}
			require.NoDirExists(t, dir)
			require.Zero(t, manager.OpenCount())
			list, err := users.Drives.List(admin.ID)
			require.NoError(t, err)
			require.Len(t, list, 1)
		})
	}
	d, err := users.Drives.Create(admin.ID, "retry", drivers.DriverTypeBBolt)
	require.NoError(t, err)
	_, err = users.Drives.beginDelete(admin.ID, d.ID)
	require.NoError(t, err)
	require.NoError(t, manager.Close())
	require.NoError(t, users.Close())
	reopened, err := OpenUserStore(path, cfg)
	require.NoError(t, err)
	defer reopened.Close()
	retry := NewDriveManager(DriveManagerConfig{Catalog: &reopened.Drives})
	defer retry.Close()
	_, _, err = retry.AcquireDrive(admin.ID, d.ID)
	require.ErrorIs(t, err, ErrNotFound)
	require.NoError(t, retry.Delete(admin.ID, d.ID))
}
