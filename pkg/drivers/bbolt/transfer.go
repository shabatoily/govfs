package bbolt

import (
	"encoding/json"
	"errors"
	"io"
	"slices"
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

// 이 크기까지는 교체와 함께 삭제해 별도 정리 커밋을 피한다.
const inlineDeleteLimit = 128 << 20

func retire(tx *bolt.Tx, e entry, obsolete *[]uuid.UUID) error {
	if e.Size <= inlineDeleteLimit {
		return tx.Bucket(dataBucket).DeleteBucket(e.Blob[:])
	}
	*obsolete = append(*obsolete, e.Blob)
	return markPending(tx, e.Blob)
}

func remove(tx *bolt.Tx, items []entry, obsolete *[]uuid.UUID) error {
	for _, e := range items {
		if err := tx.Bucket(metaBucket).Delete(pathKey(e.Path)); err != nil {
			return err
		}
		if err := tx.Bucket(indexBucket).Delete(e.ID[:]); err != nil {
			return err
		}
		if !e.IsDir {
			if err := retire(tx, e, obsolete); err != nil {
				return err
			}
		}
	}
	return nil
}

func (fs *BoltVFS) Delete(id uuid.UUID) error {
	var obsolete []uuid.UUID
	err := fs.db.Update(func(tx *bolt.Tx) error {
		e, err := lookupID(tx, id)
		if err != nil {
			return err
		}
		items, err := subtree(tx, e)
		if err != nil {
			return err
		}
		return remove(tx, items, &obsolete)
	})
	if err == nil {
		for _, id := range obsolete {
			fs.cleanup(id)
		}
	}
	return err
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

type transferPlan struct {
	dst            string
	source, target []entry
}

func planTransfer(tx *bolt.Tx, id uuid.UUID, dst string, replace []uuid.UUID) (transferPlan, error) {
	var plan transferPlan
	src, err := lookupID(tx, id)
	if err != nil {
		return plan, err
	}
	plan.dst, err = vfs.TransferPath(src.Meta, dst)
	if err != nil {
		return plan, err
	}
	if err := checkParent(tx, plan.dst); err != nil {
		return plan, err
	}
	target, err := lookup(tx, pathKey(plan.dst))
	switch {
	case errors.Is(err, vfs.ErrNotFound):
		if err := vfs.CheckReplacement(nil, replace); err != nil {
			return plan, err
		}
	case err != nil:
		return plan, err
	default:
		if err := vfs.CheckReplacement(&target.Meta, replace); err != nil {
			return plan, err
		}
		plan.target, err = subtree(tx, target)
		if err != nil {
			return plan, err
		}
	}
	plan.source, err = subtree(tx, src)
	return plan, err
}

// 디렉터리 전체에 하나의 배치 한도를 적용한다. 원본과 대상은 최종 커밋까지 변경하지 않는다.
type copyProgress struct {
	blobs  map[uuid.UUID]uuid.UUID
	item   int
	offset int64
}

func (c *copyProgress) batch(tx *bolt.Tx, items []entry) error {
	data := tx.Bucket(dataBucket)
	left := batchChunks
	for c.item < len(items) && left > 0 {
		e := items[c.item]
		if e.IsDir {
			c.item++
			continue
		}
		src := data.Bucket(e.Blob[:])
		if src == nil {
			return vfs.ErrNotFound
		}
		id, exists := c.blobs[e.ID]
		if !exists {
			id = uuid.NewV4()
			if _, err := data.CreateBucket(id[:]); err != nil {
				return err
			}
			if err := markPending(tx, id); err != nil {
				return err
			}
			c.blobs[e.ID] = id
		}
		dst := data.Bucket(id[:])
		if dst == nil || tx.Bucket(pendingBucket).Get(id[:]) == nil {
			return errChanged
		}
		for c.offset < e.Size && left > 0 {
			key := chunkKey(c.offset / chunkSize)
			value := src.Get(key)
			if int64(len(value)) != min(int64(chunkSize), e.Size-c.offset) {
				return io.ErrUnexpectedEOF
			}
			// 원본 값은 같은 트랜잭션 안에서만 사용한다.
			if err := dst.Put(key, value); err != nil {
				return err
			}
			c.offset += int64(len(value))
			left--
		}
		if c.offset == e.Size {
			c.item++
			c.offset = 0
		}
	}
	return nil
}

func (p transferPlan) apply(tx *bolt.Tx, copies map[uuid.UUID]uuid.UUID, obsolete *[]uuid.UUID) (entry, error) {
	var result entry
	if err := remove(tx, p.target, obsolete); err != nil {
		return result, err
	}
	for i, e := range p.source {
		if copies != nil {
			if !e.IsDir {
				e.Blob = copies[e.ID]
				if err := publish(tx, e.Blob); err != nil {
					return result, err
				}
			}
			e.ID = uuid.NewV4()
			e.Modified = time.Now()
		} else if err := tx.Bucket(metaBucket).Delete(pathKey(e.Path)); err != nil {
			return result, err
		}
		setPath(&e, p.dst+strings.TrimPrefix(e.Path, p.source[0].Path))
		if err := save(tx, e); err != nil {
			return result, err
		}
		if i == 0 {
			result = e
		}
	}
	return result, nil
}

func sameEntry(a, b entry) bool {
	// JSON 해석 시 동일한 시각의 시간대 포인터가 달라질 수 있다.
	a.Modified = a.Modified.UTC()
	b.Modified = b.Modified.UTC()
	return a == b
}

func (fs *BoltVFS) transfer(id uuid.UUID, dst string, duplicate bool, replace []uuid.UUID) (vfs.Meta, error) {
	var plan transferPlan
	var progress copyProgress
	if duplicate {
		progress.blobs = make(map[uuid.UUID]uuid.UUID)
	}
	var obsolete []uuid.UUID
	var result entry
	for {
		err := fs.db.Update(func(tx *bolt.Tx) error {
			first := plan.source == nil
			var err error
			if first {
				plan, err = planTransfer(tx, id, dst, replace)
				if err != nil {
					return err
				}
			}
			if duplicate {
				if err := progress.batch(tx, plan.source); err != nil {
					return err
				}
				if progress.item < len(plan.source) {
					return nil
				}
			}
			if !first {
				latest, err := planTransfer(tx, id, dst, replace)
				if err != nil {
					return err
				}
				if !slices.EqualFunc(plan.source, latest.source, sameEntry) || !slices.EqualFunc(plan.target, latest.target, sameEntry) {
					return errChanged
				}
			}
			result, err = plan.apply(tx, progress.blobs, &obsolete)
			return err
		})
		if err != nil {
			for _, blob := range progress.blobs {
				fs.cleanup(blob)
			}
			return vfs.Meta{}, err
		}
		if !duplicate || progress.item == len(plan.source) {
			break
		}
	}
	for _, blob := range obsolete {
		fs.cleanup(blob)
	}
	return result.Meta, nil
}
