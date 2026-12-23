package bbolt

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"io"
	"sync"
	"uuid"

	vfs "github.com/shabatoily/govfs"
	bolt "go.etcd.io/bbolt"
)

const chunkSize = 256 * 1024

func chunkKey(index int64) []byte {
	return binary.BigEndian.AppendUint64(nil, uint64(index)) //nolint:gosec // 청크 번호는 음수가 아닌 파일 오프셋에서 계산합니다.
}

var writeBuffers = sync.Pool{New: func() any { return new(bytes.Buffer) }}

func writeBlob(tx *bolt.Tx, e *entry, r io.Reader) error {
	e.Blob = uuid.NewV4()
	bucket, err := tx.Bucket(dataBucket).CreateBucket(e.Blob[:])
	if err != nil {
		return err
	}
	buf := writeBuffers.Get().(*bytes.Buffer)
	defer writeBuffers.Put(buf)
	buf.Reset()
	if sized, ok := r.(interface{ Len() int }); ok {
		buf.Grow(min(max(sized.Len(), 0), chunkSize) + bytes.MinRead)
	}
	input := &io.LimitedReader{R: r}
	e.Size = 0
	for {
		input.N = chunkSize
		n, err := buf.ReadFrom(input)
		if err != nil || n == 0 {
			return err
		}
		// Put은 트랜잭션이 끝날 때까지 값을 참조하므로 실제 읽은 크기만 복제한다.
		if err := bucket.Put(chunkKey(e.Size/chunkSize), bytes.Clone(buf.Bytes())); err != nil {
			return err
		}
		e.Size += n
		if n < chunkSize {
			return nil
		}
		buf.Reset()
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
	section := io.NewSectionReader(reader, 0, e.Size)
	if e.Size <= readAheadSize {
		return vfs.NewFile(&e.Meta, directReader{section}), nil
	}
	return vfs.NewFile(&e.Meta, &fileReader{SectionReader: section}), nil
}

type directReader struct{ *io.SectionReader }

func (directReader) Close() error { return nil }

const readAheadSize = 32 * 1024

var readBuffers = sync.Pool{New: func() any { return bufio.NewReaderSize(nil, readAheadSize) }}

type fileReader struct {
	*io.SectionReader
	buffer     *bufio.Reader
	sequential bool
}

func (f *fileReader) Read(p []byte) (int, error) {
	if f.buffer != nil {
		return f.buffer.Read(p)
	}
	// 탐색 직후 첫 요청은 필요한 범위만 읽고, 연속 읽기에서만 트랜잭션 수를 줄인다.
	if f.sequential && len(p) > 0 && len(p) < readAheadSize {
		f.buffer = readBuffers.Get().(*bufio.Reader)
		f.buffer.Reset(f.SectionReader)
		return f.buffer.Read(p)
	}
	n, err := f.SectionReader.Read(p)
	f.sequential = n > 0 && len(p) < readAheadSize
	return n, err
}

func (f *fileReader) Seek(offset int64, whence int) (int64, error) {
	if f.buffer != nil && whence == io.SeekCurrent {
		offset -= int64(f.buffer.Buffered())
	}
	pos, err := f.SectionReader.Seek(offset, whence)
	if err == nil {
		f.sequential = false
		if f.buffer != nil {
			f.releaseBuffer()
		}
	}
	return pos, err
}

func (f *fileReader) releaseBuffer() {
	f.buffer.Reset(nil)
	readBuffers.Put(f.buffer)
	f.buffer = nil
}

func (f *fileReader) Close() error {
	if f.buffer != nil {
		f.releaseBuffer()
	}
	return nil
}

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
