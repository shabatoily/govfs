package bbolt

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"uuid"

	vfs "github.com/shabatoily/govfs"
	bolt "go.etcd.io/bbolt"
)

func subtree(tx *bolt.Tx, root entry) ([]entry, error) {
	items := []entry{root}
	if !root.IsDir {
		return items, nil
	}
	err := scan(tx, root.Path, func(_, value []byte) error {
		var e entry
		if err := json.Unmarshal(value, &e); err != nil {
			return err
		}
		items = append(items, e)
		return nil
	})
	return items, err
}

func remove(tx *bolt.Tx, root entry) error {
	items, err := subtree(tx, root)
	if err != nil {
		return err
	}
	for _, e := range items {
		if err := tx.Bucket(metaBucket).Delete(pathKey(e.Path)); err != nil {
			return err
		}
		if err := tx.Bucket(indexBucket).Delete(e.ID[:]); err != nil {
			return err
		}
		if !e.IsDir {
			if err := tx.Bucket(dataBucket).DeleteBucket(e.Blob[:]); err != nil {
				return err
			}
		}
	}
	return nil
}

func (fs *BoltVFS) Delete(id uuid.UUID) error {
	return fs.db.Update(func(tx *bolt.Tx) error {
		e, err := lookupID(tx, id)
		if err != nil {
			return err
		}
		return remove(tx, e)
	})
}

func (fs *BoltVFS) Move(id uuid.UUID, dst string, replaceID ...uuid.UUID) (vfs.Meta, error) {
	return fs.transfer(id, dst, false, replaceID)
}

func (fs *BoltVFS) Copy(id uuid.UUID, dst string, replaceID ...uuid.UUID) (vfs.Meta, error) {
	if len(replaceID) == 0 {
		replaceID = []uuid.UUID{uuid.Nil()}
	}
	return fs.transfer(id, dst, true, replaceID)
}

func (fs *BoltVFS) transfer(id uuid.UUID, dst string, duplicate bool, replaceID []uuid.UUID) (vfs.Meta, error) {
	var result entry
	err := fs.db.Update(func(tx *bolt.Tx) error {
		src, err := lookupID(tx, id)
		if err != nil {
			return err
		}
		dst, err := vfs.TransferPath(src.Meta, dst)
		if err != nil {
			return err
		}
		if err := checkParent(tx, dst); err != nil {
			return err
		}
		if err := prepareTransfer(tx, dst, replaceID); err != nil {
			return err
		}
		items, err := subtree(tx, src)
		if err != nil {
			return err
		}
		for i, e := range items {
			if duplicate {
				if err := copyEntry(tx, &e); err != nil {
					return err
				}
			} else if err := tx.Bucket(metaBucket).Delete(pathKey(e.Path)); err != nil {
				return err
			}
			setPath(&e, dst+strings.TrimPrefix(e.Path, src.Path))
			if err := save(tx, e); err != nil {
				return err
			}
			if i == 0 {
				result = e
			}
		}
		return nil
	})
	return metaResult(result, err)
}

func prepareTransfer(tx *bolt.Tx, dst string, replaceID []uuid.UUID) error {
	target, err := lookup(tx, pathKey(dst))
	if errors.Is(err, vfs.ErrNotFound) {
		return vfs.CheckReplacement(nil, replaceID)
	}
	if err != nil {
		return err
	}
	if err := vfs.CheckReplacement(&target.Meta, replaceID); err != nil {
		return err
	}
	return remove(tx, target)
}

func copyEntry(tx *bolt.Tx, e *entry) error {
	e.ID = uuid.NewV4()
	e.Modified = time.Now()
	if e.IsDir {
		return nil
	}
	data := tx.Bucket(dataBucket)
	source := data.Bucket(e.Blob[:])
	if source == nil {
		return vfs.ErrNotFound
	}
	e.Blob = uuid.NewV4()
	target, err := data.CreateBucket(e.Blob[:])
	if err != nil {
		return err
	}
	return source.ForEach(func(k, v []byte) error {
		return target.Put(k, bytes.Clone(v))
	})
}
