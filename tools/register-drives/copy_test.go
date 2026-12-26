package main

import (
	"crypto/sha256"
	"math"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"uuid"

	db "github.com/dgraph-io/badger/v4"
	"github.com/shabatoily/govfs/internal/config"
	"github.com/shabatoily/govfs/internal/server/services"
	"github.com/shabatoily/govfs/pkg/drivers"
	"github.com/shabatoily/govfs/pkg/drivers/badger"
	"github.com/stretchr/testify/require"
)

func copyFixture(t *testing.T) (string, string, copyOptions, []uuid.UUID) {
	t.Helper()
	base := t.TempDir()
	source, catalog := filepath.Join(base, "users"), filepath.Join(base, "catalog")
	a, b := legacy(t, source)
	require.NoError(t, os.CopyFS(catalog, os.DirFS(source)))
	opts := copyOptions{true, filepath.Join(base, "old"), filepath.Join(base, "new")}
	require.NoError(t, os.Mkdir(opts.source, 0o700))
	return source, catalog, opts, []uuid.UUID{a, b}
}

func TestCopyDrives(t *testing.T) {
	for _, kind := range engines {
		t.Run(string(kind), func(t *testing.T) {
			source, catalog, opts, ids := copyFixture(t)
			want := map[uuid.UUID]string{}
			for i, id := range ids {
				path := filepath.Join(opts.source, id.String())
				sizes := []int{0, 256<<10 + i}
				if kind == drivers.DriverTypeBBolt {
					path += ".db"
					if i == 0 {
						sizes = append(sizes, 20<<20+1)
					}
				}
				_, want[id] = seed(t, driveConfig(kind, path), sizes)
			}
			drives, err := register(source, catalog, kind, opts)
			require.NoError(t, err)
			require.Len(t, drives, 2)
			cfg := config.VfsConfig{Driver: driveConfig(kind, opts.target), DefaultDriver: kind, AllowedDrivers: []drivers.DriverType{kind}, MaxDrivesPerUser: 2}
			u, err := services.OpenUserStore(catalog, cfg)
			require.NoError(t, err)
			defer u.Close()
			for _, id := range ids {
				d, err := u.Drives.Default(id)
				require.NoError(t, err)
				require.Contains(t, drives, d)
				v, err := u.Drives.Open(d)
				require.NoError(t, err)
				got, err := contents(v)
				require.NoError(t, err)
				require.Equal(t, want[id], got)
				require.NoError(t, v.Close())
			}
		})
	}
}

func TestCopyFailure(t *testing.T) {
	for _, kind := range engines {
		t.Run(string(kind), func(t *testing.T) {
			source, catalog, opts, ids := copyFixture(t)
			for i, id := range ids {
				path := filepath.Join(opts.source, id.String())
				if kind == drivers.DriverTypeBBolt {
					path += ".db"
				}
				seed(t, driveConfig(kind, path), []int{12})
				if i == 0 {
					continue
				}
				switch kind {
				case drivers.DriverTypeBadger:
					path = filepath.Join(path, badger.DefaultSecretFilename)
				case drivers.DriverTypeLocalStorage:
					path = filepath.Join(path, "사진", "12")
				}
				require.NoError(t, os.WriteFile(path, []byte("bad"), 0o600))
			}
			_, err := register(source, catalog, kind, opts)
			require.Error(t, err)
			require.NoDirExists(t, opts.target)
			cfg := badger.Config{Path: catalog}
			store, err := db.Open(cfg.Options().WithLogger(nil))
			require.NoError(t, err)
			require.NoError(t, store.View(func(tx *db.Txn) error { _, err := collect(tx, kind); return err }))
			require.NoError(t, store.Close())
		})
	}
}

func TestCopyPermissionFailureRemovesPartialTarget(t *testing.T) {
	source, _, opts, ids := copyFixture(t)
	firstPath := filepath.Join(opts.source, ids[0].String()+".db")
	secondPath := filepath.Join(opts.source, ids[1].String()+".db")
	seed(t, driveConfig(drivers.DriverTypeBBolt, firstPath), []int{32})
	seed(t, driveConfig(drivers.DriverTypeBBolt, secondPath), []int{64})
	require.NoError(t, os.Chmod(secondPath, 0))
	defer func() { require.NoError(t, os.Chmod(secondPath, 0o600)) }()
	drives := []services.Drive{
		{UserID: ids[0], ID: uuid.NewV4(), Driver: drivers.DriverTypeBBolt},
		{UserID: ids[1], ID: uuid.NewV4(), Driver: drivers.DriverTypeBBolt},
	}

	err := opts.copyDrives(drives)
	require.Error(t, err)
	require.NoDirExists(t, opts.target)
	require.FileExists(t, firstPath)
	require.FileExists(t, secondPath)
	require.DirExists(t, source)
}

func TestCopyDiskFullAfterPartialCopyRemovesTarget(t *testing.T) {
	_, _, opts, ids := copyFixture(t)
	firstPath := filepath.Join(opts.source, ids[0].String()+".db")
	secondPath := filepath.Join(opts.source, ids[1].String()+".db")
	seed(t, driveConfig(drivers.DriverTypeBBolt, firstPath), []int{32})
	seed(t, driveConfig(drivers.DriverTypeBBolt, secondPath), []int{64})
	drives := []services.Drive{
		{UserID: ids[0], ID: uuid.NewV4(), Driver: drivers.DriverTypeBBolt},
		{UserID: ids[1], ID: uuid.NewV4(), Driver: drivers.DriverTypeBBolt},
	}
	copied := 0
	err := opts.copyDrivesUsing(drives, func(src, dst *os.Root, file entry) error {
		if copied == 1 {
			return syscall.ENOSPC
		}
		copied++
		return file.copy(src, dst)
	})
	require.ErrorIs(t, err, syscall.ENOSPC)
	require.Equal(t, 1, copied)
	require.NoDirExists(t, opts.target)
	require.FileExists(t, firstPath)
	require.FileExists(t, secondPath)
}

func TestCopyGuards(t *testing.T) {
	source, catalog, o, ids := copyFixture(t)
	for _, invalid := range []copyOptions{{true, o.source, ""}, {false, o.source, o.target}, {true, o.source, filepath.Join(o.source, "new")}, {true, o.source, catalog}} {
		require.Error(t, invalid.validate(source, catalog))
	}
	require.Error(t, checkSpace(o.source, math.MaxInt64))
	_, err := register(source, catalog, drivers.DriverType("unknown"), o)
	require.ErrorContains(t, err, "unsupported driver")
	require.NoDirExists(t, o.target)
	require.Error(t, checkSpace(filepath.Dir(o.target), math.MaxInt64))
	root, err := os.OpenRoot(o.source)
	require.NoError(t, err)
	defer root.Close()
	name := ids[0].String() + ".db"
	drives := []services.Drive{{UserID: ids[0], ID: uuid.NewV4(), Driver: drivers.DriverTypeBBolt}}
	_, _, err = inventory(root, drives)
	require.Error(t, err)
	require.NoError(t, os.Symlink(catalog, filepath.Join(o.source, name)))
	_, _, err = inventory(root, drives)
	require.Error(t, err)
	require.NoError(t, root.WriteFile("file", []byte("bad"), 0o600))
	h := sha256.Sum256([]byte("old"))
	require.ErrorContains(t, entry{dst: "file", size: 3}.verify(root, h[:]), "SHA-256")
}
