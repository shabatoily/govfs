package services

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	badgerdb "github.com/dgraph-io/badger/v4"
	"github.com/shabatoily/govfs/internal/config"
	"github.com/shabatoily/govfs/internal/types"
	"github.com/shabatoily/govfs/pkg/drivers"
	"github.com/shabatoily/govfs/pkg/drivers/badger"
)

const (
	schemaVersion  = "1"
	privateDirMode = 0o700
)

var schemaKey = []byte("schema:version")

func driverRoot(cfg drivers.Config, kind drivers.DriverType) string {
	switch kind {
	case drivers.DriverTypeBadger:
		return cfg.Badger.Path
	case drivers.DriverTypeBBolt:
		return cfg.BBolt.Path
	case drivers.DriverTypeLocalStorage:
		return cfg.LocalStorage.Path
	}
	return ""
}

// 생성 전에도 존재하는 상위 경로의 심볼릭 링크를 해석한다.
func resolvedRoot(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	var tail string
	for {
		root, err := filepath.EvalSymlinks(abs)
		if err == nil {
			return filepath.Join(root, tail), nil
		}
		if !errors.Is(err, os.ErrNotExist) || filepath.Dir(abs) == abs {
			return "", err
		}
		tail = filepath.Join(filepath.Base(abs), tail)
		abs = filepath.Dir(abs)
	}
}

func validateCatalog(path string, cfg config.VfsConfig) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("system.path is required")
	}
	if cfg.MaxDrivesPerUser < 1 || cfg.MaxBytesPerDrive < 0 || cfg.MaxBytesPerUser < 0 ||
		!slices.Contains(cfg.AllowedDrivers, cfg.DefaultDriver) {
		return errors.New("invalid drive limit or default driver")
	}
	for _, kind := range cfg.AllowedDrivers {
		if strings.TrimSpace(driverRoot(cfg.Driver, kind)) == "" {
			return fmt.Errorf("missing root or unsupported driver: %s", kind)
		}
	}
	if cfg.Driver.Badger.InMemory {
		return errors.New("persistent drives require disk storage")
	}
	var roots []string
	for _, dir := range []string{path, cfg.Driver.Badger.Path, cfg.Driver.BBolt.Path, cfg.Driver.LocalStorage.Path} {
		if dir == "" {
			continue
		}
		root, err := resolvedRoot(dir)
		if err != nil {
			return err
		}
		for _, prev := range roots {
			if rel, e := filepath.Rel(prev, root); e == nil && filepath.IsLocal(rel) {
				return errors.New("overlapping system or drive paths")
			}
			if rel, e := filepath.Rel(root, prev); e == nil && filepath.IsLocal(rel) {
				return errors.New("overlapping system or drive paths")
			}
		}
		roots = append(roots, root)
	}
	return nil
}

func openCatalog(path string, cfg config.VfsConfig, key []byte) (*UserStore, error) {
	if len(key) != badger.DefaultSecretKeySize {
		return nil, errors.New("invalid system encryption key")
	}
	opts := badger.Config{Path: path, EncryptKey: key}
	db, err := badgerdb.Open(opts.Options())
	if err != nil {
		return nil, err
	}
	return &UserStore{db: db, Drives: DriveStore{db: db, cfg: cfg}}, nil
}

// InitializeCatalog는 새 경로만 점유한다. 중단된 초기화는 운영자 확인 없이 덮어쓰지 않는다.
func InitializeCatalog(path string, cfg config.VfsConfig, admin config.AdminConfig) (err error) {
	if err := validateCatalog(path, cfg); err != nil {
		return err
	}
	username := admin.Username
	password := admin.Password
	if normalizeUsername(username) == "" || password == "" {
		return errors.New("initial admin credentials are required")
	}
	path = filepath.Clean(path)
	if err := os.MkdirAll(filepath.Dir(path), privateDirMode); err != nil {
		return err
	}
	if err := os.Mkdir(path, privateDirMode); err != nil {
		return fmt.Errorf("system catalog requires a new directory: %w", err)
	}
	key, err := badger.GenerateEncryptionKey(filepath.Join(path, badger.DefaultSecretFilename), badger.DefaultSecretKeySize)
	if err != nil {
		return err
	}
	users, err := openCatalog(path, cfg, key)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, users.Close()) }()
	if _, err = users.Create(username, password, types.RoleAdmin); err != nil {
		return err
	}
	return users.db.Update(CompleteCatalog)
}

func CompleteCatalog(tx *badgerdb.Txn) error {
	return tx.Set(schemaKey, []byte(schemaVersion))
}

// OpenUserStore는 기존 키를 명시적으로 읽어 누락된 키가 자동 생성되지 않도록 한다.
func OpenUserStore(path string, cfg config.VfsConfig) (*UserStore, error) {
	if err := validateCatalog(path, cfg); err != nil {
		return nil, err
	}
	if err := CheckBadgerFiles(path); err != nil {
		return nil, fmt.Errorf("system catalog unavailable (use govfs init for a new installation): %w", err)
	}
	key, err := os.ReadFile(filepath.Join(path, badger.DefaultSecretFilename))
	if err != nil {
		return nil, err
	}
	users, err := openCatalog(path, cfg, key)
	if err != nil {
		return nil, err
	}
	err = users.db.View(func(tx *badgerdb.Txn) error {
		item, err := tx.Get(schemaKey)
		if err != nil {
			return err
		}
		return item.Value(func(v []byte) error {
			if string(v) != schemaVersion {
				return fmt.Errorf("unsupported version %q", v)
			}
			return nil
		})
	})
	if err != nil {
		return nil, errors.Join(fmt.Errorf("invalid system catalog schema: %w", err), users.Close())
	}
	return users, nil
}

func CheckBadgerFiles(path string) error {
	for _, name := range []string{"MANIFEST", "KEYREGISTRY", badger.DefaultSecretFilename} {
		if err := checkFile(filepath.Join(path, name)); err != nil {
			return err
		}
	}
	return nil
}

func checkFile(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return fmt.Errorf("invalid storage file: %s", path)
	}
	return nil
}
