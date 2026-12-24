package services

import (
	"errors"
	"os"
	"path/filepath"
	"time"
	"uuid"

	db "github.com/dgraph-io/badger/v4"
	"github.com/goccy/go-json"
)

// 삭제 상태와 기본값을 한 트랜잭션에서 검사한다. 중단된 삭제는 같은 UUID로 재시도할 수 있다.
func (s *DriveStore) beginDelete(owner, id uuid.UUID) (Drive, error) {
	var d Drive
	err := s.db.Update(func(tx *db.Txn) error {
		var err error
		d, err = ownedDrive(tx, owner, id)
		if err != nil {
			return err
		}
		item, err := tx.Get(defaultKey(owner))
		if err != nil {
			return err
		}
		primary, err := indexedDriveID(item)
		if err != nil {
			return err
		}
		if primary == id {
			return ErrDefaultDrive
		}
		if _, err := readDrive(tx, owner, primary); err != nil {
			return err
		}
		if d.Status == driveDeleting {
			return nil
		}
		if d.Status != driveReady {
			return ErrNotFound
		}
		d.Status = driveDeleting
		d.UpdatedAt = time.Now().UTC()
		data, err := json.Marshal(d)
		if err != nil {
			return err
		}
		return tx.Set(driveKey(id), data)
	})
	return d, err
}

func (s *DriveStore) finishDelete(d Drive) error {
	root := driverRoot(s.cfg.Driver, d.Driver)
	if root == "" {
		return errors.New("missing drive root")
	}
	dir, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer dir.Close()
	if err := dir.RemoveAll(filepath.Join(d.UserID.String(), d.ID.String())); err != nil {
		return err
	}
	return s.db.Update(func(tx *db.Txn) error {
		for _, key := range [][]byte{driveKey(d.ID), driveNameKey(d.UserID, d.Name), append(ownerPrefix(d.UserID), d.ID.String()...)} {
			if err := tx.Delete(key); err != nil {
				return err
			}
		}
		return nil
	})
}

// Delete는 신규 획득만 먼저 차단한다. 마지막 반납과 파일 삭제를 기다리는 동안 다른 드라이브는 계속 사용한다.
func (m *DriveManager) Delete(owner, id uuid.UUID) error {
	m.mu.Lock()
	if m.closed || m.catalog == nil {
		m.mu.Unlock()
		return os.ErrClosed
	}
	if current, ok := m.deleting[id]; ok {
		m.mu.Unlock()
		if current != owner {
			return ErrNotFound
		}
		return ErrDriveDeleting
	}
	d, err := m.catalog.beginDelete(owner, id)
	if err != nil {
		m.mu.Unlock()
		return err
	}
	m.deleting[id] = owner
	defer func() { m.mu.Lock(); delete(m.deleting, id); m.mu.Unlock() }()
	entry, open := m.drives[id]
	if open && entry.users > 0 {
		entry.closeRequested = true
		entry.closed = make(chan error, 1)
		m.drives[id] = entry
		m.mu.Unlock()
		err = <-entry.closed
	} else {
		delete(m.drives, id)
		m.mu.Unlock()
		if open {
			err = entry.drive.Close()
		}
	}
	if err != nil {
		return err
	}
	return m.catalog.finishDelete(d)
}
