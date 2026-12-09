package bbolt

import (
	"encoding/binary"
	"io"
	"uuid"

	vfs "github.com/shabatoily/govfs"
	bolt "go.etcd.io/bbolt"
)

const chunkSize = 256 * 1024

func chunkKey(index int64) []byte {
	return binary.BigEndian.AppendUint64(nil, uint64(index)) //nolint:gosec // 청크 번호는 음수가 아닌 파일 오프셋에서 계산합니다.
}

func writeBlob(tx *bolt.Tx, e *entry, r io.Reader) error {
	e.Blob = uuid.NewV4()
	bucket, err := tx.Bucket(dataBucket).CreateBucket(e.Blob[:])
	if err != nil {
		return err
	}
	e.Size = 0
	for {
		chunk, err := io.ReadAll(io.LimitReader(r, chunkSize))
		if err != nil {
			return err
		}
		if len(chunk) > 0 {
			if err := bucket.Put(chunkKey(e.Size/chunkSize), chunk); err != nil {
				return err
			}
			e.Size += int64(len(chunk))
		}
		if len(chunk) < chunkSize {
			return nil
		}
	}
}

func (fs *BoltVFS) Open(id uuid.UUID) (*vfs.File, error) {
	var e entry
	err := fs.db.View(func(tx *bolt.Tx) error {
		var err error
		e, err = lookupID(tx, id)
		return err
	})
	if err != nil {
		return nil, err
	}
	if e.IsDir {
		return vfs.NewFile(&e.Meta, nil), nil
	}
	reader := blobReader{fs.db, e.Blob}
	return vfs.NewFile(&e.Meta, &fileReader{io.NewSectionReader(reader, 0, e.Size)}), nil
}

// 읽기 트랜잭션을 호출 단위로 종료해 열린 파일이 DB 확장을 막지 않게 합니다.
type fileReader struct{ *io.SectionReader }

func (fileReader) Close() error { return nil }

type blobReader struct {
	db *bolt.DB
	id uuid.UUID
}

func (r blobReader) ReadAt(p []byte, offset int64) (int, error) {
	total := 0
	err := r.db.View(func(tx *bolt.Tx) error {
		bucket := tx.Bucket(dataBucket).Bucket(r.id[:])
		if bucket == nil {
			return vfs.ErrNotFound
		}
		for total < len(p) {
			chunk := bucket.Get(chunkKey(offset / chunkSize))
			start := int(offset % chunkSize)
			if start >= len(chunk) {
				return io.ErrUnexpectedEOF
			}
			n := copy(p[total:], chunk[start:])
			total += n
			offset += int64(n)
		}
		return nil
	})
	return total, err
}
