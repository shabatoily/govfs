package bbolt

import (
	"archive/tar"
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"uuid"

	vfs "github.com/shabatoily/govfs"
	bolt "go.etcd.io/bbolt"
)

const archiveMeta = "govfs.bbolt.meta"

type countWriter struct {
	io.Writer
	written uint64
}

func (w *countWriter) Write(p []byte) (int, error) {
	n, err := w.Writer.Write(p)
	if n > 0 {
		w.written += uint64(n)
	}
	return n, err
}

// Backup은 전체 스냅샷을 tar.gz로 기록하고 기록한 바이트 수를 반환합니다.
func (fs *BoltVFS) Backup(w io.Writer, _ uint64) (uint64, error) {
	count := &countWriter{Writer: w}
	err := fs.db.View(func(tx *bolt.Tx) error {
		gz := gzip.NewWriter(count)
		tw := tar.NewWriter(gz)
		snapshotErr := scan(tx, vfs.Root, func(_, value []byte) error {
			var e entry
			if err := json.Unmarshal(value, &e); err != nil {
				return err
			}
			return backupEntry(tx, tw, e)
		})
		return errors.Join(snapshotErr, tw.Close(), gz.Close())
	})
	return count.written, err
}

func backupEntry(tx *bolt.Tx, tw *tar.Writer, e entry) error {
	meta, err := json.Marshal(e.Meta)
	if err != nil {
		return err
	}
	h := &tar.Header{
		Name:       strings.TrimPrefix(e.Path, "/"),
		Mode:       int64(defaultFileMode),
		Size:       e.Size,
		Typeflag:   tar.TypeReg,
		PAXRecords: map[string]string{archiveMeta: string(meta)},
	}
	if e.IsDir {
		h.Typeflag = tar.TypeDir
		h.Mode = int64(vfs.DefaultDirMode)
	}
	if err := tw.WriteHeader(h); err != nil || e.IsDir {
		return err
	}
	bucket := tx.Bucket(dataBucket).Bucket(e.Blob[:])
	if bucket == nil {
		return vfs.ErrNotFound
	}
	return bucket.ForEach(func(_, value []byte) error {
		_, err := tw.Write(value)
		return err
	})
}

// Load는 tar.gz 스냅샷을 검증한 후 기존 데이터를 한 트랜잭션에서 교체합니다.
func (fs *BoltVFS) Load(r io.Reader, _ int) error {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	return fs.db.Update(func(tx *bolt.Tx) error {
		for _, name := range [][]byte{metaBucket, indexBucket, dataBucket, pendingBucket} {
			if err := tx.DeleteBucket(name); err != nil {
				return err
			}
		}
		if err := initBuckets(tx); err != nil {
			return err
		}
		for {
			h, err := tr.Next()
			if errors.Is(err, io.EOF) {
				// 끝까지 읽어 gzip 체크섬과 모든 데이터를 확인합니다.
				var extra [1]byte
				_, err := io.ReadFull(gz, extra[:])
				if err == nil {
					return errors.New("bbolt: unexpected data after archive")
				}
				if errors.Is(err, io.EOF) {
					return nil
				}
				return err
			}
			if err != nil {
				return err
			}
			if err := restoreEntry(tx, tr, h); err != nil {
				return err
			}
		}
	})
}

func restoreEntry(tx *bolt.Tx, r io.Reader, h *tar.Header) error {
	var e entry
	if err := json.Unmarshal([]byte(h.PAXRecords[archiveMeta]), &e.Meta); err != nil {
		return err
	}
	p, err := cleanPath(e.Path)
	if err != nil || p == vfs.Root || e.ID == uuid.Nil() {
		return vfs.ErrInvalidPath
	}
	originalPath := e.Path
	setPath(&e, p)
	if e.Path != originalPath || "/"+h.Name != e.Path || h.Size != e.Size {
		return vfs.ErrInvalidPath
	}
	if err := checkParent(tx, p); err != nil {
		return err
	}
	if tx.Bucket(metaBucket).Get(pathKey(p)) != nil || tx.Bucket(indexBucket).Get(e.ID[:]) != nil {
		return vfs.ErrAlreadyExists
	}
	if e.IsDir {
		if h.Typeflag != tar.TypeDir || e.Size != 0 {
			return vfs.ErrInvalidPath
		}
	} else {
		if h.Typeflag != tar.TypeReg {
			return vfs.ErrInvalidPath
		}
		if err := writeBlob(tx, &e, r); err != nil {
			return err
		}
		if e.Size != h.Size {
			return io.ErrUnexpectedEOF
		}
	}
	return save(tx, e)
}
