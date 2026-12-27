package services

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"uuid"

	db "github.com/dgraph-io/badger/v4"
	"github.com/goccy/go-json"
)

const pendingDrivePrefix = "pending-drive:"

type pendingDrive struct {
	Drive Drive  `json:"drive"`
	Root  string `json:"root"`
}

func pendingDriveKey(id uuid.UUID) []byte { return []byte(pendingDrivePrefix + id.String()) }

func (s *DriveStore) beginCreate(d Drive) (pendingDrive, error) {
	root, err := resolvedRoot(driverRoot(s.cfg.Driver, d.Driver))
	if err != nil {
		return pendingDrive{}, err
	}
	pending := pendingDrive{Drive: d, Root: root}
	data, err := json.Marshal(pending)
	if err != nil {
		return pendingDrive{}, err
	}
	if err := s.db.Update(func(tx *db.Txn) error {
		return tx.Set(pendingDriveKey(d.ID), data)
	}); err != nil {
		return pendingDrive{}, err
	}
	// 저장소를 만들기 전에 복구 기록을 디스크에 반영한다.
	return pending, s.db.Sync()
}

func (s *DriveStore) clearCreate(id uuid.UUID) error {
	return s.db.Update(func(tx *db.Txn) error { return tx.Delete(pendingDriveKey(id)) })
}

func (s *DriveStore) discardCreate(pending pendingDrive) error {
	d := pending.Drive
	root := driverRoot(s.cfg.Driver, d.Driver)
	if root == "" {
		return errors.New("missing drive root")
	}
	resolved, err := resolvedRoot(root)
	if err != nil {
		return err
	}
	if resolved != pending.Root {
		return errors.New("drive root changed after creation began")
	}
	if err := removeDriveStorage(d, resolved); err != nil {
		return err
	}
	return s.clearCreate(d.ID)
}

func removeDriveStorage(d Drive, root string) error {
	if root == "" || d.UserID == uuid.Nil() || d.ID == uuid.Nil() {
		return errors.New("invalid drive or missing storage root")
	}
	dir, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.RemoveAll(filepath.Join(d.UserID.String(), d.ID.String()))
}

// RecoverLifecycle은 요청을 받기 전에 미등록 저장소를 정리하고 중단된 삭제를 재시도한다.
func (s *DriveStore) RecoverLifecycle() error {
	var creating []pendingDrive
	var deleting []Drive
	var recoveryErr error
	err := s.db.View(func(tx *db.Txn) error {
		it := tx.NewIterator(db.DefaultIteratorOptions)
		defer it.Close()
		prefix := []byte(pendingDrivePrefix)
		for it.Seek(prefix); it.ValidForPrefix(prefix); it.Next() {
			item := it.Item()
			var pending pendingDrive
			err := item.Value(func(data []byte) error { return json.Unmarshal(data, &pending) })
			if err == nil && !bytes.Equal(item.Key(), pendingDriveKey(pending.Drive.ID)) {
				err = errors.New("invalid pending drive key")
			}
			if err == nil {
				// 등록된 드라이브는 복구 기록과 함께 존재하더라도 삭제하지 않는다.
				_, err = tx.Get(driveKey(pending.Drive.ID))
				if errors.Is(err, db.ErrKeyNotFound) {
					creating = append(creating, pending)
					continue
				}
				if err == nil {
					err = errors.New("pending drive is already registered")
				}
			}
			recoveryErr = errors.Join(recoveryErr, fmt.Errorf("%s: %w", item.Key(), err))
		}
		prefix = []byte("drive:")
		for it.Seek(prefix); it.ValidForPrefix(prefix); it.Next() {
			item := it.Item()
			var d Drive
			if err := item.Value(func(data []byte) error { return json.Unmarshal(data, &d) }); err != nil {
				recoveryErr = errors.Join(recoveryErr, fmt.Errorf("%s: %w", item.Key(), err))
			} else if d.Status == driveDeleting && bytes.Equal(item.Key(), driveKey(d.ID)) {
				deleting = append(deleting, d)
			}
		}
		return nil
	})
	if err != nil {
		return errors.Join(recoveryErr, err)
	}
	for _, pending := range creating {
		if err := s.discardCreate(pending); err != nil {
			recoveryErr = errors.Join(recoveryErr, fmt.Errorf("discard drive %s: %w", pending.Drive.ID, err))
		}
	}
	for _, d := range deleting {
		current, err := s.beginDelete(d.UserID, d.ID)
		if err == nil {
			err = s.finishDelete(current)
		}
		if err != nil {
			recoveryErr = errors.Join(recoveryErr, fmt.Errorf("delete drive %s: %w", d.ID, err))
		}
	}
	return recoveryErr
}
