// Package main은 단일 드라이브 시스템 DB의 오프라인 복사본에 기본 드라이브를 등록한다.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
	"uuid"

	db "github.com/dgraph-io/badger/v4"
	"github.com/shabatoily/govfs/internal/server/services"
	"github.com/shabatoily/govfs/internal/types"
	"github.com/shabatoily/govfs/pkg/drivers"
	"github.com/shabatoily/govfs/pkg/drivers/badger"
)

func main() {
	source := flag.String("source", "", "Original system/users directory (never opened as a database)")
	catalog := flag.String("catalog", "", "Offline copy of system/users")
	driver := flag.String("driver", "", "Old vfs.driver.type (bbolt, badger, localstorage)")
	var opts copyOptions
	flag.BoolVar(&opts.enabled, "copy", false, "Copy and verify all drives before registration")
	flag.StringVar(&opts.source, "source-root", "", "Old driver root (required with -copy)")
	flag.StringVar(&opts.target, "target-root", "", "New, nonexistent driver root (required with -copy)")
	flag.Parse()
	if *source == "" || *catalog == "" || *driver == "" || flag.NArg() != 0 {
		flag.Usage()
		os.Exit(2)
	}
	drives, err := register(*source, *catalog, drivers.DriverType(*driver), opts)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println("userUUID\tdriveUUID\tdriver")
	for _, d := range drives {
		fmt.Printf("%s\t%s\t%s\n", d.UserID, d.ID, d.Driver)
	}
}

// 원본과 동일한 경로, 하드 링크, 일부 파일만 복사된 디렉터리는 열지 않는다.
func checkCopy(source, catalog string) error {
	if err := services.CheckBadgerFiles(source); err != nil {
		return err
	}
	if err := services.CheckBadgerFiles(catalog); err != nil {
		return err
	}
	files, err := os.ReadDir(source)
	if err != nil {
		return err
	}
	copies, err := os.ReadDir(catalog)
	if err != nil {
		return err
	}
	if len(files) != len(copies) {
		return errors.New("catalog file count mismatch")
	}
	for i, f := range files {
		a, err := f.Info()
		if err != nil {
			return err
		}
		b, err := copies[i].Info()
		if err != nil {
			return err
		}
		if a.Name() != b.Name() || !a.Mode().IsRegular() || !b.Mode().IsRegular() || a.Size() != b.Size() || os.SameFile(a, b) {
			return fmt.Errorf("expected an independent copy of %s", a.Name())
		}
	}
	return nil
}

func register(source, catalog string, kind drivers.DriverType, opts copyOptions) ([]services.Drive, error) {
	switch kind {
	case drivers.DriverTypeBBolt, drivers.DriverTypeBadger, drivers.DriverTypeLocalStorage:
	default:
		return nil, errors.New("unsupported driver")
	}
	if err := opts.validate(source, catalog); err != nil {
		return nil, err
	}
	if err := checkCopy(source, catalog); err != nil {
		return nil, err
	}
	key, err := os.ReadFile(filepath.Join(catalog, badger.DefaultSecretFilename))
	if err != nil {
		return nil, err
	}
	if len(key) != badger.DefaultSecretKeySize {
		return nil, errors.New("invalid catalog key")
	}
	cfg := badger.Config{Path: catalog, EncryptKey: key}
	store, err := db.Open(cfg.Options().WithLogger(nil).WithSyncWrites(true))
	if err != nil {
		return nil, err
	}
	var drives []services.Drive
	err = store.View(func(tx *db.Txn) error {
		var readErr error
		drives, readErr = collect(tx, kind)
		return readErr
	})
	if err == nil && opts.enabled {
		err = opts.copyDrives(drives)
	}
	if err != nil {
		return nil, errors.Join(err, store.Close())
	}
	err = store.Update(func(tx *db.Txn) error {
		for _, d := range drives {
			if err := services.RegisterDrive(tx, d, true); err != nil {
				return err
			}
		}
		return services.CompleteCatalog(tx)
	})
	if err := errors.Join(err, store.Close()); err != nil {
		return nil, err
	}
	return drives, nil
}

// 구 시스템의 키만 허용한다. 이미 등록된 DB는 UUID를 다시 발급하지 않는다.
func collect(tx *db.Txn, kind drivers.DriverType) ([]services.Drive, error) {
	it := tx.NewIterator(db.DefaultIteratorOptions)
	defer it.Close()
	now := time.Now().UTC()
	var drives []services.Drive
	admin := false
	for it.Rewind(); it.Valid(); it.Next() {
		item := it.Item()
		key := string(item.Key())
		if strings.HasPrefix(key, "username:") || strings.HasPrefix(key, "event:") {
			continue
		}
		if !strings.HasPrefix(key, "user:") {
			return nil, errors.New("expected a single-drive catalog without drive metadata")
		}
		var u services.User
		if err := item.Value(func(data []byte) error { return json.Unmarshal(data, &u) }); err != nil {
			return nil, err
		}
		if u.ID == uuid.Nil() || key != "user:"+string(u.ID[:]) || !u.Role.Valid() {
			return nil, errors.New("invalid user record")
		}
		index, err := tx.Get([]byte("username:" + u.Username))
		if err != nil {
			return nil, err
		}
		id, err := index.ValueCopy(nil)
		if err != nil || !bytes.Equal(id, u.ID[:]) {
			return nil, errors.New("invalid username index")
		}
		admin = admin || (u.Role == types.RoleAdmin && !u.Disabled)
		drives = append(drives, services.Drive{
			ID: uuid.NewV4(), UserID: u.ID, Name: "내 드라이브",
			Driver: kind, Status: "ready", CreatedAt: now, UpdatedAt: now,
		})
	}
	if !admin {
		return nil, errors.New("no active administrator")
	}
	return drives, nil
}
