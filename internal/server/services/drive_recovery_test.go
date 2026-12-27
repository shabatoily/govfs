package services

import (
	"path/filepath"
	"testing"
	"uuid"

	"github.com/shabatoily/govfs/internal/config"
	"github.com/stretchr/testify/require"
)

func TestRecoverDriveLifecycle(t *testing.T) {
	path, cfg := catalogConfig(t)
	cfg.MaxDrivesPerUser = len(cfg.AllowedDrivers) + 1
	require.NoError(t, InitializeCatalog(path, cfg, config.AdminConfig{Username: "admin", Password: "password"}))
	users, err := OpenUserStore(path, cfg)
	require.NoError(t, err)
	admin, err := users.ByUsername("admin")
	require.NoError(t, err)
	primary, err := users.Drives.Default(admin.ID)
	require.NoError(t, err)
	_, primaryPath, err := primary.storage(cfg.Driver)
	require.NoError(t, err)

	var removed []string
	for _, kind := range cfg.AllowedDrivers {
		// 계정 생성은 사용자 레코드를 쓰기 전에 기본 저장소를 준비한다.
		orphan, _, err := users.Drives.prepare(uuid.NewV4(), "내 드라이브", kind)
		require.NoError(t, err)
		_, dir, err := orphan.storage(cfg.Driver)
		require.NoError(t, err)
		removed = append(removed, dir)

		d, err := users.Drives.Create(admin.ID, string(kind), kind)
		require.NoError(t, err)
		_, err = users.Drives.beginDelete(admin.ID, d.ID)
		require.NoError(t, err)
		_, dir, err = d.storage(cfg.Driver)
		require.NoError(t, err)
		removed = append(removed, dir)
	}
	// 디렉터리를 만들기 전 중단된 경우도 재시도할 수 있다.
	missing := Drive{ID: uuid.NewV4(), UserID: admin.ID, Driver: primary.Driver}
	_, err = users.Drives.beginCreate(missing)
	require.NoError(t, err)
	require.NoError(t, users.Close())

	users, err = OpenUserStore(path, cfg)
	require.NoError(t, err)
	defer users.Close()
	require.NoError(t, users.Drives.RecoverLifecycle())
	require.NoError(t, users.Drives.RecoverLifecycle())
	for _, dir := range removed {
		require.NoDirExists(t, dir)
	}
	require.DirExists(t, primaryPath)
	list, err := users.Drives.List(admin.ID)
	require.NoError(t, err)
	require.Equal(t, []Drive{primary}, list)

	orphan, _, err := users.Drives.prepare(admin.ID, "extra", primary.Driver)
	require.NoError(t, err)
	_, dir, err := orphan.storage(cfg.Driver)
	require.NoError(t, err)
	original := users.Drives.cfg.Driver
	changed := filepath.Join(t.TempDir(), "other-root")
	users.Drives.cfg.Driver.Badger.Path = changed
	users.Drives.cfg.Driver.BBolt.Path = changed
	users.Drives.cfg.Driver.LocalStorage.Path = changed
	require.ErrorContains(t, users.Drives.RecoverLifecycle(), "drive root changed")
	require.DirExists(t, dir)
	users.Drives.cfg.Driver = original
	require.NoError(t, users.Drives.RecoverLifecycle())
	require.NoDirExists(t, dir)
}
