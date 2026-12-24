package bbolt

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"log"
	"time"
	"uuid"

	vfs "github.com/shabatoily/govfs"
	bolt "go.etcd.io/bbolt"
)

const (
	// 저장 형식은 유지하고 한 트랜잭션에서 처리할 청크 수만 제한한다.
	batchBytes  = 20 << 20
	batchChunks = batchBytes / chunkSize
)

var (
	pendingBucket = []byte("pending")
	errChanged    = errors.New("bbolt: file changed during transfer")
)

// pending에는 아직 공개되지 않았거나 교체되어 더 이상 참조되지 않는 Blob만 등록한다.
func markPending(tx *bolt.Tx, id uuid.UUID) error {
	return tx.Bucket(pendingBucket).Put(id[:], []byte{1})
}

func publish(tx *bolt.Tx, id uuid.UUID) error {
	pending := tx.Bucket(pendingBucket)
	if pending.Get(id[:]) == nil {
		return errChanged
	}
	return pending.Delete(id[:])
}

// 복원이나 최종 커밋으로 표시가 사라진 Blob은 절대 삭제하지 않는다.
func (fs *BoltVFS) reap(id uuid.UUID) error {
	for {
		done := false
		err := fs.db.Update(func(tx *bolt.Tx) error {
			pending := tx.Bucket(pendingBucket)
			data := tx.Bucket(dataBucket)
			b := data.Bucket(id[:])
			if pending.Get(id[:]) == nil {
				done = true
				return nil
			}
			if b != nil {
				last, _ := b.Cursor().Last()
				if len(last) == 8 && binary.BigEndian.Uint64(last) >= batchChunks {
					end := binary.BigEndian.Uint64(last)
					for i := range uint64(batchChunks) {
						if err := b.Delete(binary.BigEndian.AppendUint64(nil, end-i)); err != nil {
							return err
						}
					}
					return nil
				}
				if err := data.DeleteBucket(id[:]); err != nil {
					return err
				}
			}
			done = true
			return pending.Delete(id[:])
		})
		if err != nil || done {
			return err
		}
	}
}

func (fs *BoltVFS) recoverPending() error {
	var ids []uuid.UUID
	err := fs.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket(pendingBucket).ForEach(func(k, _ []byte) error {
			var id uuid.UUID
			if len(k) != len(id) {
				return errors.New("bbolt: invalid pending blob")
			}
			copy(id[:], k)
			ids = append(ids, id)
			return nil
		})
	})
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := fs.reap(id); err != nil {
			return err
		}
	}
	return nil
}

// 커밋 후 정리 실패는 이미 성공한 쓰기를 취소하지 않는다. 남은 표시는 재시작 시 처리한다.
func (fs *BoltVFS) cleanup(id uuid.UUID) {
	if err := fs.reap(id); err != nil {
		log.Printf("bbolt: deferred blob cleanup: %v", err)
	}
}

// 정확히 한 배치인 입력도 단일 커밋으로 처리하기 위해 한 바이트 더 읽는다.
// 이전 트랜잭션이 끝난 뒤에만 청크 메모리를 재사용한다.
func readBatch(input *io.LimitedReader, buf, next *bytes.Buffer, chunks [][]byte) (int, bool, error) {
	// 첫 청크는 풀의 버퍼를 그대로 사용해 작은 파일의 고정 할당을 피한다.
	input.N = int64(chunkSize - buf.Len())
	if _, err := buf.ReadFrom(input); err != nil {
		return 0, false, err
	}
	if buf.Len() == 0 {
		return 0, true, nil
	}
	chunks[0] = buf.Bytes()
	if buf.Len() < chunkSize {
		return 1, true, nil
	}
	for i := 1; i < len(chunks); i++ {
		if chunks[i] == nil {
			chunks[i] = make([]byte, chunkSize)
		}
		chunk := chunks[i]
		// 마지막 바이트와 함께 전달된 오류도 보존한다.
		for n := 0; n < chunkSize; {
			m, err := input.R.Read(chunk[n:])
			n += m
			if err == io.EOF {
				if n == 0 {
					return i, true, nil
				}
				chunks[i] = chunk[:n]
				return i + 1, true, nil
			}
			if err != nil {
				return 0, false, err
			}
		}
	}
	input.N = 1
	next.Reset()
	n, err := next.ReadFrom(input)
	return len(chunks), n == 0, err
}

func (fs *BoltVFS) store(e *entry, r io.Reader, previous *entry) error {
	e.Blob = uuid.NewV4()
	e.Size = 0
	buf := writeBuffers.Get().(*bytes.Buffer)
	defer writeBuffers.Put(buf)
	buf.Reset()
	if sized, ok := r.(interface{ Len() int }); ok {
		buf.Grow(min(max(sized.Len(), 0), chunkSize) + bytes.MinRead)
	}
	input := &io.LimitedReader{R: r}
	var next bytes.Buffer
	var chunks [batchChunks][]byte
	var obsolete []uuid.UUID
	staged := false
	defer func() {
		if staged {
			fs.cleanup(e.Blob)
		}
	}()
	for {
		n, last, err := readBatch(input, buf, &next, chunks[:])
		if err != nil {
			return err
		}
		err = fs.db.Update(func(tx *bolt.Tx) error {
			if err := appendBatch(tx, e, chunks[:n], last); err != nil {
				return err
			}
			if !last {
				return nil
			}
			return finishWrite(tx, e, previous, &obsolete)
		})
		if err != nil {
			return err
		}
		staged = !last
		if last {
			break
		}
		buf.Reset()
		buf.Write(next.Bytes())
	}
	for _, id := range obsolete {
		fs.cleanup(id)
	}
	return nil
}

func appendBatch(tx *bolt.Tx, e *entry, chunks [][]byte, last bool) error {
	data := tx.Bucket(dataBucket)
	first := e.Size == 0
	var b *bolt.Bucket
	if first {
		var err error
		b, err = data.CreateBucket(e.Blob[:])
		if err != nil {
			return err
		}
		if !last {
			if err := markPending(tx, e.Blob); err != nil {
				return err
			}
		}
	} else {
		b = data.Bucket(e.Blob[:])
		if b == nil || tx.Bucket(pendingBucket).Get(e.Blob[:]) == nil {
			return errChanged
		}
	}
	for _, chunk := range chunks {
		if err := b.Put(chunkKey(e.Size/chunkSize), chunk); err != nil {
			return err
		}
		e.Size += int64(len(chunk))
	}
	if last && !first {
		return publish(tx, e.Blob)
	}
	return nil
}

func finishWrite(tx *bolt.Tx, e, previous *entry, obsolete *[]uuid.UUID) error {
	if previous == nil {
		if err := checkCreate(tx, e.Path); err != nil {
			return err
		}
	} else {
		current, err := lookupID(tx, previous.ID)
		if err != nil {
			return err
		}
		if current.Blob != previous.Blob || current.Path != previous.Path {
			return errChanged
		}
		e.Comments = current.Comments
		if err := retire(tx, *previous, obsolete); err != nil {
			return err
		}
	}
	e.Modified = time.Now()
	return save(tx, *e)
}

func checkCreate(tx *bolt.Tx, p string) error {
	if err := checkParent(tx, p); err != nil {
		return err
	}
	if tx.Bucket(metaBucket).Get(pathKey(p)) != nil {
		return vfs.ErrAlreadyExists
	}
	return nil
}
