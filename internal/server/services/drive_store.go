package services

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"uuid"

	badgerdb "github.com/dgraph-io/badger/v4"
	"github.com/goccy/go-json"
	vfs "github.com/shabatoily/govfs"
	"github.com/shabatoily/govfs/internal/config"
	"github.com/shabatoily/govfs/pkg/drivers"
	"github.com/shabatoily/govfs/pkg/drivers/bbolt"
	"github.com/shabatoily/govfs/pkg/drivers/localstorage"
)

const (
	driveReady    = "ready"
	driveDeleting = "deleting"
)

var (
	ErrInvalidDrive  = errors.New("invalid drive name or driver")
	ErrDriveLimit    = errors.New("drive limit reached")
	ErrDefaultDrive  = errors.New("switch the default drive before deleting it")
	ErrDriveDeleting = errors.New("drive deletion in progress")
)

type Drive struct {
	ID        uuid.UUID          `json:"id"`
	UserID    uuid.UUID          `json:"userId"`
	Name      string             `json:"name"`
	Driver    drivers.DriverType `json:"driver"`
	Status    string             `json:"status"`
	CreatedAt time.Time          `json:"createdAt"`
	UpdatedAt time.Time          `json:"updatedAt"`
}

// DriveStore는 UserStore와 동일한 시스템 DB와 트랜잭션을 사용한다.
type DriveStore struct {
	createMu sync.Mutex
	db       *badgerdb.DB
	cfg      config.VfsConfig
}

func driveKey(id uuid.UUID) []byte       { return []byte("drive:" + id.String()) }
func defaultKey(owner uuid.UUID) []byte  { return []byte("default-drive:" + owner.String()) }
func ownerPrefix(owner uuid.UUID) []byte { return []byte("user-drive:" + owner.String() + ":") }

func (d Drive) storage(cfg drivers.Config) (drivers.Config, string, error) {
	root := driverRoot(cfg, d.Driver)
	if root == "" || d.UserID == uuid.Nil() || d.ID == uuid.Nil() {
		return cfg, "", errors.New("invalid drive or missing storage root")
	}
	dir := filepath.Join(root, d.UserID.String(), d.ID.String())
	cfg.Type = d.Driver
	switch d.Driver {
	case drivers.DriverTypeBadger:
		cfg.Badger.Path = dir
		cfg.Badger.EncryptKey = nil
	case drivers.DriverTypeBBolt:
		cfg.BBolt.Path = filepath.Join(dir, "drive.db")
	case drivers.DriverTypeLocalStorage:
		cfg.LocalStorage.Path = dir
	}
	return cfg, dir, nil
}

// 메타데이터가 커밋되기 전에는 새 디렉터리를 다른 요청에 노출하지 않는다.
func (s *DriveStore) prepare(user uuid.UUID, name string, kind drivers.DriverType) (Drive, func() error, error) {
	name = strings.TrimSpace(name)
	if name == "" || !slices.Contains(s.cfg.AllowedDrivers, kind) {
		return Drive{}, nil, ErrInvalidDrive
	}
	now := time.Now().UTC()
	d := Drive{ID: uuid.NewV4(), UserID: user, Name: name, Driver: kind, Status: driveReady, CreatedAt: now, UpdatedAt: now}
	cfg, dir, err := d.storage(s.cfg.Driver)
	if err != nil {
		return Drive{}, nil, err
	}
	if err := os.MkdirAll(filepath.Dir(dir), privateDirMode); err != nil {
		return Drive{}, nil, err
	}
	if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		if err == nil {
			err = os.ErrExist
		}
		return Drive{}, nil, err
	}
	pending, err := s.beginCreate(d)
	if err != nil {
		return Drive{}, nil, err
	}
	if err := os.Mkdir(dir, privateDirMode); err != nil {
		return Drive{}, nil, errors.Join(err, s.clearCreate(d.ID))
	}
	cleanup := func() error { return s.discardCreate(pending) }
	fs, err := drivers.New(&cfg)
	if err == nil {
		err = fs.Close()
	}
	if err != nil {
		return Drive{}, nil, errors.Join(err, cleanup())
	}
	return d, cleanup, nil
}

func driveNameKey(owner uuid.UUID, name string) []byte {
	return []byte("drive-name:" + owner.String() + ":" + name)
}

func completeDriveCreate(tx *badgerdb.Txn, d Drive, primary bool) error {
	if err := RegisterDrive(tx, d, primary); err != nil {
		return err
	}
	return tx.Delete(pendingDriveKey(d.ID))
}

func RegisterDrive(tx *badgerdb.Txn, d Drive, primary bool) error {
	nameKey := driveNameKey(d.UserID, d.Name)
	if _, err := tx.Get(nameKey); err == nil {
		return ErrAlreadyExists
	} else if !errors.Is(err, badgerdb.ErrKeyNotFound) {
		return err
	}
	data, err := json.Marshal(d)
	if err != nil {
		return err
	}
	if err := tx.Set(driveKey(d.ID), data); err != nil {
		return err
	}
	if err := tx.Set(append(ownerPrefix(d.UserID), d.ID.String()...), d.ID[:]); err != nil {
		return err
	}
	if err := tx.Set(nameKey, d.ID[:]); err != nil {
		return err
	}
	if primary {
		return tx.Set(defaultKey(d.UserID), d.ID[:])
	}
	return nil
}

func readDrive(tx *badgerdb.Txn, owner, id uuid.UUID) (Drive, error) {
	d, err := ownedDrive(tx, owner, id)
	if err == nil && d.Status != driveReady {
		return Drive{}, ErrNotFound
	}
	return d, err
}

func (s *DriveStore) Get(owner, id uuid.UUID) (Drive, error) {
	var d Drive
	err := s.db.View(func(tx *badgerdb.Txn) error {
		var err error
		d, err = readDrive(tx, owner, id)
		return err
	})
	return d, err
}

func ownedDrive(tx *badgerdb.Txn, owner, id uuid.UUID) (Drive, error) {
	var d Drive
	item, err := tx.Get(driveKey(id))
	if errors.Is(err, badgerdb.ErrKeyNotFound) {
		return d, ErrNotFound
	}
	if err != nil {
		return d, err
	}
	if err := item.Value(func(v []byte) error { return json.Unmarshal(v, &d) }); err != nil {
		return Drive{}, err
	}
	if d.UserID != owner || d.ID != id {
		return Drive{}, ErrNotFound
	}
	return d, nil
}

func (s *DriveStore) Default(owner uuid.UUID) (Drive, error) {
	var d Drive
	err := s.db.View(func(tx *badgerdb.Txn) error {
		item, err := tx.Get(defaultKey(owner))
		if errors.Is(err, badgerdb.ErrKeyNotFound) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		id, err := indexedDriveID(item)
		if err != nil {
			return err
		}
		d, err = readDrive(tx, owner, id)
		return err
	})
	return d, err
}

func (s *DriveStore) Open(d Drive) (vfs.VFS, error) {
	return d.Open(s.cfg.Driver)
}

// Open은 등록 전 복제본 검증에도 동일한 경로와 기존 저장소 검사를 적용한다.
func (d Drive) Open(roots drivers.Config) (vfs.VFS, error) {
	cfg, dir, err := d.storage(roots)
	if err != nil {
		return nil, err
	}
	switch d.Driver {
	case drivers.DriverTypeBBolt:
		if err = checkFile(cfg.BBolt.Path); err == nil {
			return bbolt.OpenExisting(&cfg.BBolt)
		}
	case drivers.DriverTypeBadger:
		err = CheckBadgerFiles(dir)
	case drivers.DriverTypeLocalStorage:
		err = checkFile(filepath.Join(dir, localstorage.IndexFileName))
	}
	if err != nil {
		return nil, fmt.Errorf("drive %s unavailable: %w", d.ID, err)
	}
	return drivers.New(&cfg)
}

// List는 실제 파일 저장소를 열지 않고 소유자의 드라이브 목록만 조회한다.
func (s *DriveStore) List(owner uuid.UUID) ([]Drive, error) {
	list, _, err := s.ListWithDefault(owner)
	return list, err
}

// ListWithDefault는 동시 변경에도 같은 시점의 목록과 기본값을 반환한다.
func (s *DriveStore) ListWithDefault(owner uuid.UUID) ([]Drive, uuid.UUID, error) {
	var primary uuid.UUID
	list := []Drive{}
	err := s.db.View(func(tx *badgerdb.Txn) error {
		if _, err := readUser(tx, owner); err != nil {
			return err
		}
		item, err := tx.Get(defaultKey(owner))
		if err != nil {
			return err
		}
		primary, err = indexedDriveID(item)
		if err != nil {
			return err
		}
		prefix := ownerPrefix(owner)
		it := tx.NewIterator(badgerdb.DefaultIteratorOptions)
		defer it.Close()
		for it.Seek(prefix); it.ValidForPrefix(prefix); it.Next() {
			id, err := indexedDriveID(it.Item())
			if err != nil {
				return err
			}
			d, err := ownedDrive(tx, owner, id)
			if err != nil {
				return err
			}
			list = append(list, d)
		}
		return nil
	})
	return list, primary, err
}

func indexedDriveID(item *badgerdb.Item) (uuid.UUID, error) {
	var id uuid.UUID
	err := item.Value(func(v []byte) error {
		if len(v) != len(id) {
			return errors.New("invalid drive ID")
		}
		copy(id[:], v)
		return nil
	})
	return id, err
}

// Create는 개수 확인부터 등록까지 직렬화하여 동시 생성으로 제한을 넘지 않도록 한다.
func (s *DriveStore) Create(owner uuid.UUID, name string, kind drivers.DriverType) (Drive, error) {
	s.createMu.Lock()
	defer s.createMu.Unlock()
	drives, err := s.List(owner)
	if err != nil {
		return Drive{}, err
	}
	if len(drives) >= s.cfg.MaxDrivesPerUser {
		return Drive{}, ErrDriveLimit
	}
	for _, existing := range drives {
		if existing.Name == strings.TrimSpace(name) {
			return Drive{}, ErrAlreadyExists
		}
	}
	d, cleanup, err := s.prepare(owner, name, kind)
	if err != nil {
		return Drive{}, err
	}
	err = s.db.Update(func(tx *badgerdb.Txn) error { return completeDriveCreate(tx, d, false) })
	if err != nil {
		return Drive{}, errors.Join(err, cleanup())
	}
	return d, nil
}

// Rename은 이름 인덱스와 표시 이름만 교체한다. 엔진과 물리 경로는 고정한다.
func (s *DriveStore) Rename(owner, id uuid.UUID, name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return ErrInvalidDrive
	}
	return s.db.Update(func(tx *badgerdb.Txn) error {
		d, err := readDrive(tx, owner, id)
		if err != nil || d.Name == name {
			return err
		}
		if err := tx.Delete(driveNameKey(owner, d.Name)); err != nil {
			return err
		}
		d.Name = name
		d.UpdatedAt = time.Now().UTC()
		return RegisterDrive(tx, d, false)
	})
}

func (s *DriveStore) SetDefault(owner, id uuid.UUID) error {
	return s.db.Update(func(tx *badgerdb.Txn) error {
		if _, err := readDrive(tx, owner, id); err != nil {
			return err
		}
		return tx.Set(defaultKey(owner), id[:])
	})
}
