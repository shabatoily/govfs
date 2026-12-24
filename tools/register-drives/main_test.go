package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"uuid"

	vfs "github.com/shabatoily/govfs"

	db "github.com/dgraph-io/badger/v4"
	"github.com/shabatoily/govfs/internal/config"
	"github.com/shabatoily/govfs/internal/server/services"
	"github.com/shabatoily/govfs/internal/types"
	"github.com/shabatoily/govfs/pkg/drivers"
	"github.com/shabatoily/govfs/pkg/drivers/badger"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"
)

var engines = []drivers.DriverType{drivers.DriverTypeBBolt, drivers.DriverTypeBadger, drivers.DriverTypeLocalStorage}

const password = "Test-admin123!"

// 구 서버의 사용자 키와 사용자명 인덱스는 UUID 원본 바이트를 사용한다.
func legacy(t *testing.T, source string) (uuid.UUID, uuid.UUID) {
	t.Helper()
	cfg := badger.Config{Path: source}
	require.NoError(t, os.MkdirAll(cfg.Path, 0o700))
	store, err := db.Open(cfg.Options().WithLogger(nil))
	require.NoError(t, err)
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.MinCost)
	require.NoError(t, err)
	a, b := uuid.NewV4(), uuid.NewV4()
	users := []services.User{{ID: a, Username: "admin", Role: types.RoleAdmin, PasswordHash: hash, SessionVersion: 7}, {ID: b, Username: "member", Role: types.RoleUser, Disabled: true, PasswordHash: hash}}
	require.NoError(t, store.Update(func(tx *db.Txn) error {
		for _, u := range users {
			data, err := json.Marshal(u)
			if err != nil {
				return err
			}
			if err := tx.Set(append([]byte("user:"), u.ID[:]...), data); err != nil {
				return err
			}
			if err := tx.Set([]byte("username:"+u.Username), u.ID[:]); err != nil {
				return err
			}
		}
		event, err := json.Marshal(services.UserEvent{UserID: a, Action: "login"})
		if err != nil {
			return err
		}
		return tx.Set([]byte("event:1"), event)
	}))
	require.NoError(t, store.Close())
	return a, b
}

func driveConfig(kind drivers.DriverType, path string) drivers.Config {
	c := drivers.Config{Type: kind}
	switch kind {
	case drivers.DriverTypeBBolt:
		c.BBolt.Path = path
	case drivers.DriverTypeBadger:
		c.Badger.Path = path
	case drivers.DriverTypeLocalStorage:
		c.LocalStorage.Path = path
	}
	return c
}

func TestRegister(t *testing.T) {
	for _, kind := range engines {
		t.Run(string(kind), func(t *testing.T) {
			base := t.TempDir()
			source, catalog := filepath.Join(base, "users"), filepath.Join(base, "catalog")
			a, b := legacy(t, source)
			_, err := register(source, source, kind)
			require.Error(t, err)
			require.NoError(t, os.CopyFS(catalog, os.DirFS(source)))
			drives, err := register(source, catalog, kind)
			require.NoError(t, err)
			require.Len(t, drives, 2)
			_, err = register(source, catalog, kind)
			require.Error(t, err)
			cfg := config.VfsConfig{
				Driver:        driveConfig(kind, filepath.Join(base, "volumes")),
				DefaultDriver: kind, AllowedDrivers: []drivers.DriverType{kind}, MaxDrivesPerUser: 2,
			}
			u, err := services.OpenUserStore(catalog, cfg)
			require.NoError(t, err)
			admin, err := u.Authenticate("admin", password)
			require.NoError(t, err)
			require.Equal(t, a, admin.ID)
			require.EqualValues(t, 7, admin.SessionVersion)
			member, err := u.ByID(b)
			require.NoError(t, err)
			require.True(t, member.Disabled)
			require.Equal(t, types.RoleUser, member.Role)
			events, _, err := u.ListEvents(1, 10, nil)
			require.NoError(t, err)
			require.Len(t, events, 1)
			require.Equal(t, a, events[0].UserID)
			for _, e := range drives {
				d, err := u.Drives.Default(e.UserID)
				require.NoError(t, err)
				require.Equal(t, e, d)
			}
			require.NoError(t, u.Close())
			require.NoDirExists(t, filepath.Join(base, "volumes"))
		})
	}
}

// 파일 순서와 가상 루트는 엔진별로 다르므로 경로 순으로 실제 항목만 비교한다.
func contents(drive vfs.VFS) (string, error) {
	tree, err := drive.Tree(vfs.Root)
	if err != nil {
		return "", err
	}
	var files []vfs.Meta
	for node := range tree.Walk() {
		if node.Meta.Path != vfs.Root {
			files = append(files, node.Meta)
		}
	}
	slices.SortFunc(files, func(a, b vfs.Meta) int { return strings.Compare(a.Path, b.Path) })
	h := sha256.New()
	enc := json.NewEncoder(h)
	for _, m := range files {
		byID, err := drive.Stat(m.ID)
		if err != nil {
			return "", err
		}
		if byID.Path != m.Path || byID.Size != m.Size {
			return "", fmt.Errorf("invalid file index: %s", m.ID)
		}
		if err := enc.Encode(m); err != nil {
			return "", err
		}
		if m.IsDir {
			continue
		}
		f, err := drive.Open(m.ID)
		if err != nil {
			return "", err
		}
		n, err := io.Copy(h, f)
		if err := errors.Join(err, f.Close()); err != nil {
			return "", err
		}
		if n != m.Size {
			return "", fmt.Errorf("size mismatch: %s", m.ID)
		}
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

func seed(t *testing.T, cfg drivers.Config, sizes []int) (uuid.UUID, string) {
	t.Helper()
	v, err := drivers.New(&cfg)
	require.NoError(t, err)
	_, err = v.Mkdir("/사진")
	require.NoError(t, err)
	_, err = v.Mkdir("/사진/빈 폴더")
	require.NoError(t, err)
	var last uuid.UUID
	for _, n := range sizes {
		f, err := v.Create(fmt.Sprintf("/사진/%d", n), bytes.NewReader(bytes.Repeat([]byte{42}, n)))
		require.NoError(t, err)
		last = f.ID
	}
	_, err = v.WriteComments(last, "원본")
	require.NoError(t, err)
	require.NoError(t, v.Close())
	v, err = drivers.New(&cfg)
	require.NoError(t, err)
	digest, err := contents(v)
	require.NoError(t, err)
	require.NoError(t, v.Close())
	return last, digest
}

func TestReplacement(t *testing.T) {
	for _, kind := range engines {
		t.Run(string(kind), func(t *testing.T) {
			base := t.TempDir()
			catalog := filepath.Join(base, "catalog")
			root := filepath.Join(base, "volumes")
			old := uuid.NewV4()
			sizes := []int{0, 256<<10 - 1, 256 << 10, 256<<10 + 1}
			if kind == drivers.DriverTypeBBolt {
				sizes = append(sizes, 20<<20-1, 20<<20, 20<<20+1)
			}
			src := filepath.Join(base, old.String())
			if kind == drivers.DriverTypeBBolt {
				src += ".db"
			}
			oldCfg := driveConfig(kind, src)
			last, want := seed(t, oldCfg, sizes)
			cfg := config.VfsConfig{Driver: driveConfig(kind, root), DefaultDriver: kind, AllowedDrivers: []drivers.DriverType{kind}, MaxDrivesPerUser: 2}
			require.NoError(t, services.InitializeCatalog(catalog, cfg, config.AdminConfig{Username: "admin", Password: password}))
			u, err := services.OpenUserStore(catalog, cfg)
			require.NoError(t, err)
			user, err := u.ByUsername("admin")
			require.NoError(t, err)
			first, err := u.Drives.Default(user.ID)
			require.NoError(t, err)
			d, err := u.Drives.Create(user.ID, "가족 사진", kind)
			require.NoError(t, err)
			require.NoError(t, u.Drives.SetDefault(user.ID, d.ID))
			require.NoError(t, u.Drives.Rename(user.ID, d.ID, "여행 기록"))
			require.NoError(t, u.Close())

			for _, drive := range []services.Drive{first, d} {
				dir := filepath.Join(root, user.ID.String(), drive.ID.String())
				dst := dir
				if kind == drivers.DriverTypeBBolt {
					dst = filepath.Join(dir, "drive.db")
				}
				require.NoError(t, os.Rename(dst, dst+".empty"))
				if kind == drivers.DriverTypeBBolt {
					data, err := os.ReadFile(src)
					require.NoError(t, err)
					require.NoError(t, os.WriteFile(dst, data, 0o600))
				} else {
					require.NoError(t, os.CopyFS(dst, os.DirFS(src)))
				}
			}
			u, err = services.OpenUserStore(catalog, cfg)
			require.NoError(t, err)
			got, err := u.Drives.Default(user.ID)
			require.NoError(t, err)
			require.Equal(t, d.ID, got.ID)
			require.Equal(t, "여행 기록", got.Name)
			v, err := u.Drives.Open(got)
			require.NoError(t, err)
			digest, err := contents(v)
			require.NoError(t, err)
			require.Equal(t, want, digest)
			f, err := v.Open(last)
			require.NoError(t, err)
			_, err = f.Seek(256<<10, io.SeekStart)
			require.NoError(t, err)
			b := make([]byte, 1)
			_, err = io.ReadFull(f, b)
			require.NoError(t, err)
			require.Equal(t, byte(42), b[0])
			require.NoError(t, f.Close())
			_, err = v.Write(last, strings.NewReader("new"))
			require.NoError(t, err)
			_, err = v.Move(last, "/moved")
			require.NoError(t, err)
			tmp, err := v.Create("/tmp", strings.NewReader("x"))
			require.NoError(t, err)
			require.NoError(t, v.Delete(tmp.ID))
			require.NoError(t, v.Close())
			require.NoError(t, u.Close())
			u, err = services.OpenUserStore(catalog, cfg)
			require.NoError(t, err)
			v, err = u.Drives.Open(got)
			require.NoError(t, err)
			meta, err := v.Stat(last)
			require.NoError(t, err)
			require.Equal(t, "/moved", meta.Path)
			require.EqualValues(t, 3, meta.Size)
			_, err = v.Stat(tmp.ID)
			require.Error(t, err)
			require.NoError(t, v.Close())
			v, err = u.Drives.Open(first)
			require.NoError(t, err)
			digest, err = contents(v)
			require.NoError(t, err)
			require.Equal(t, want, digest)
			require.NoError(t, v.Close())
			require.NoError(t, u.Close())
			v, err = drivers.New(&oldCfg)
			require.NoError(t, err)
			digest, err = contents(v)
			require.NoError(t, err)
			require.Equal(t, want, digest)
			require.NoError(t, v.Close())
		})
	}
}
