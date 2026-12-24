package services

import (
	"bytes"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"uuid"

	badgerdb "github.com/dgraph-io/badger/v4"
	"github.com/shabatoily/govfs/internal/config"
	"github.com/shabatoily/govfs/internal/types"
	"github.com/shabatoily/govfs/pkg/drivers"
	"github.com/stretchr/testify/require"
)

func catalogConfig(t *testing.T) (string, config.VfsConfig) {
	root := t.TempDir()
	cfg := config.VfsConfig{
		DefaultDriver:    drivers.DriverTypeBBolt,
		AllowedDrivers:   []drivers.DriverType{drivers.DriverTypeBBolt, drivers.DriverTypeBadger, drivers.DriverTypeLocalStorage},
		MaxDrivesPerUser: 3,
	}
	cfg.Driver.BBolt.Path = filepath.Join(root, "bolt")
	cfg.Driver.Badger.Path = filepath.Join(root, "badger")
	cfg.Driver.LocalStorage.Path = filepath.Join(root, "local")
	return filepath.Join(root, "system"), cfg
}

func TestCatalogDefaults(t *testing.T) {
	path, cfg := catalogConfig(t)
	require.NoError(t, InitializeCatalog(path, cfg, config.AdminConfig{Username: "admin", Password: "password"}))
	users, err := OpenUserStore(path, cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = users.Close() })
	admin, err := users.Authenticate("admin", "password")
	require.NoError(t, err)
	first, err := users.Drives.Default(admin.ID)
	require.NoError(t, err)
	require.Equal(t, "내 드라이브", first.Name)
	require.Equal(t, drivers.DriverTypeBBolt, first.Driver)
	require.FileExists(t, filepath.Join(cfg.Driver.BBolt.Path, admin.ID.String(), first.ID.String(), "drive.db"))
	member, err := users.Create("member", "password", types.RoleUser)
	require.NoError(t, err)
	require.ErrorIs(t, users.Drives.SetDefault(member.ID, first.ID), ErrNotFound)
	_, err = users.Drives.Create(admin.ID, " 내 드라이브 ", drivers.DriverTypeLocalStorage)
	require.ErrorIs(t, err, ErrAlreadyExists)
	_, err = users.Drives.Create(admin.ID, " ", "badger")
	require.Error(t, err)
	_, err = users.Drives.Create(admin.ID, "test", "unsupported")
	require.Error(t, err)
	second, err := users.Drives.Create(admin.ID, " 가족 사진 ", drivers.DriverTypeLocalStorage)
	require.NoError(t, err)
	require.Equal(t, "가족 사진", second.Name)
	manager := NewDriveManager(DriveManagerConfig{Resolve: users.Drives.Default, Open: users.Drives.Open})
	t.Cleanup(func() { _ = manager.Close() })
	old, release, err := manager.Acquire(admin.ID)
	require.NoError(t, err)
	defer release()
	_, err = old.Create("/private", bytes.NewBufferString("data"))
	require.NoError(t, err)
	require.NoError(t, users.Drives.SetDefault(admin.ID, second.ID))
	current, err := manager.Drive(admin.ID)
	require.NoError(t, err)
	_, err = current.StatByPath("/private")
	require.Error(t, err)
	require.NoError(t, manager.CloseDrive(admin.ID))
	require.Equal(t, 1, manager.OpenCount())
	release()
	require.Zero(t, manager.OpenCount())
	require.NoError(t, manager.Close())
	require.NoError(t, users.Close())

	cfg.DefaultDriver = drivers.DriverTypeBadger
	cfg.AllowedDrivers = []drivers.DriverType{drivers.DriverTypeBadger}
	reopened, err := OpenUserStore(path, cfg)
	require.NoError(t, err)
	defer reopened.Close()
	persisted, err := reopened.Drives.Default(admin.ID)
	require.NoError(t, err)
	require.Equal(t, second, persisted)
	require.ErrorIs(t, reopened.Drives.Rename(member.ID, second.ID, "foreign"), ErrNotFound)
	require.ErrorIs(t, reopened.Drives.Rename(admin.ID, second.ID, first.Name), ErrAlreadyExists)
	require.NoError(t, reopened.Drives.Rename(admin.ID, second.ID, "여행 기록"))
	renamed, err := reopened.Drives.Default(admin.ID)
	require.NoError(t, err)
	require.Equal(t, "여행 기록", renamed.Name)
	require.Equal(t, second.ID, renamed.ID)
	require.Equal(t, second.Driver, renamed.Driver)
	_, err = reopened.Drives.Create(admin.ID, "new", drivers.DriverTypeBBolt)
	require.Error(t, err)
	fs, err := reopened.Drives.Open(renamed)
	require.NoError(t, err)
	require.NoError(t, fs.Close())
	another, err := reopened.Create("another", "password", types.RoleUser)
	require.NoError(t, err)
	fresh, err := reopened.Drives.Default(another.ID)
	require.NoError(t, err)
	require.Equal(t, drivers.DriverTypeBadger, fresh.Driver)
	fs, err = reopened.Drives.Open(fresh)
	require.NoError(t, err)
	require.NoError(t, fs.Close())
}

func TestCatalogConcurrentLimit(t *testing.T) {
	path, cfg := catalogConfig(t)
	cfg.MaxDrivesPerUser = 2
	require.NoError(t, InitializeCatalog(path, cfg, config.AdminConfig{Username: "admin", Password: "password"}))
	users, err := OpenUserStore(path, cfg)
	require.NoError(t, err)
	defer users.Close()
	admin, err := users.ByUsername("admin")
	require.NoError(t, err)
	var wg sync.WaitGroup
	for _, name := range []string{"one", "two", "three"} {
		wg.Go(func() { _, _ = users.Drives.Create(admin.ID, name, drivers.DriverTypeBBolt) })
	}
	wg.Wait()
	list, err := users.Drives.List(admin.ID)
	require.NoError(t, err)
	require.Len(t, list, 2)
}

func TestCatalogInvalidState(t *testing.T) {
	path, cfg := catalogConfig(t)
	require.Error(t, InitializeCatalog(filepath.Join(cfg.Driver.BBolt.Path, "system"), cfg, config.AdminConfig{Username: "admin", Password: "password"}))
	require.Error(t, InitializeCatalog(path, cfg, config.AdminConfig{Username: "admin"}))
	require.NoDirExists(t, path)
	require.NoError(t, InitializeCatalog(path, cfg, config.AdminConfig{Username: "admin", Password: "password"}))
	users, err := OpenUserStore(path, cfg)
	require.NoError(t, err)
	defer users.Close()
	_, err = users.Drives.Default(uuid.NewV4())
	require.ErrorIs(t, err, ErrNotFound)
	require.NoError(t, users.db.Update(func(tx *badgerdb.Txn) error { return tx.Set(schemaKey, []byte("future")) }))
	require.NoError(t, users.Close())
	_, err = OpenUserStore(path, cfg)
	require.ErrorContains(t, err, "schema")
	secret := filepath.Join(path, ".secret")
	require.NoError(t, os.Rename(secret, secret+".backup"))
	_, err = OpenUserStore(path, cfg)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.NoFileExists(t, secret)
}

func TestCatalogDoesNotRecreateMissingStorage(t *testing.T) {
	path, cfg := catalogConfig(t)
	require.NoError(t, InitializeCatalog(path, cfg, config.AdminConfig{Username: "admin", Password: "password"}))
	users, err := OpenUserStore(path, cfg)
	require.NoError(t, err)
	defer users.Close()
	admin, err := users.ByUsername("admin")
	require.NoError(t, err)
	for _, kind := range cfg.AllowedDrivers {
		t.Run(string(kind), func(t *testing.T) {
			drive, err := users.Drives.Default(admin.ID)
			require.NoError(t, err)
			if kind != drive.Driver {
				drive, err = users.Drives.Create(admin.ID, string(kind), kind)
				require.NoError(t, err)
			}
			_, dir, err := drive.storage(cfg.Driver)
			require.NoError(t, err)
			require.NoError(t, os.Rename(dir, dir+".backup"))
			_, err = users.Drives.Open(drive)
			require.ErrorIs(t, err, os.ErrNotExist)
			require.NoDirExists(t, dir)
		})
	}
}

func TestCatalogFailedProvisionDoesNotPublishUser(t *testing.T) {
	path, cfg := catalogConfig(t)
	require.NoError(t, InitializeCatalog(path, cfg, config.AdminConfig{Username: "admin", Password: "password"}))
	cfg.DefaultDriver = drivers.DriverTypeLocalStorage
	require.NoError(t, os.WriteFile(cfg.Driver.LocalStorage.Path, []byte("blocked"), 0o600))
	users, err := OpenUserStore(path, cfg)
	require.NoError(t, err)
	defer users.Close()
	_, err = users.Create("failed", "password", types.RoleUser)
	require.Error(t, err)
	_, err = users.ByUsername("failed")
	require.ErrorIs(t, err, ErrNotFound)
}
