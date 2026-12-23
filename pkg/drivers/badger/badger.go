// Package badger는 BadgerDB를 백엔드 저장소로 사용하는 VFS 드라이버 구현을 제공합니다.
package badger

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"uuid"

	"github.com/dgraph-io/badger/v4"
	vfs "github.com/shabatoily/govfs"
	"github.com/shabatoily/govfs/pkg/log"
)

const (
	// Byte는 크기 단위의 기본 바이트입니다.
	Byte int64 = 1
	// KiB는 키비바이트(1024 bytes)입니다.
	KiB = 1024 * Byte
	// MiB는 메비바이트(1024 KiB)입니다.
	MiB = 1024 * KiB
	// DefaultSecretFilename은 암호화 키를 저장하는 기본 파일명입니다.
	DefaultSecretFilename = ".secret"
	// DefaultSecretKeySize는 생성할 암호화 키의 기본 길이(바이트)입니다.
	DefaultSecretKeySize = 32
	// DefaultIndexCacheSize는 BadgerDB의 기본 인덱스 캐시 크기(MiB)입니다.
	DefaultIndexCacheSize int64 = 100
	// DefaultBlockCacheSize는 사용자 드라이브의 기본 블록 캐시 크기(MiB)입니다.
	DefaultBlockCacheSize int64 = 256
	// ChunkSize는 데이터를 저장할 때 분할하는 기본 청크 크기입니다.
	ChunkSize = 256 * KiB
)

var bufPool = sync.Pool{
	New: func() any {
		b := make([]byte, ChunkSize)
		return &b
	},
}

var (
	// prefixMeta key: `meta:{path}` value: `vfs.Meta`
	prefixMeta = []byte("meta:")
	// prefixBlob key: `blob:{ID}` value: `[]byte`
	prefixBlob = []byte("blob:")
	// prefixIndex key: `index:{ID}` value: `uuid.UUID`
	prefixIndex = []byte("index:")
)

// Config는 BadgerDB 드라이버의 설정을 정의합니다.
type Config struct {
	// Context는 드라이버의 생명주기를 관리하는 컨텍스트입니다.
	Context context.Context `json:"-"`
	// Path는 DB 파일이 저장될 경로입니다.
	Path string `json:"path"`
	// CacheSize는 인덱스 캐시 크기(MiB)입니다.
	CacheSize int64 `json:"cacheSize"`
	// BlockCacheSize는 블록 캐시 크기(MiB)입니다.
	BlockCacheSize int64 `json:"blockCacheSize"`
	// EncryptKey는 데이터 암호화에 사용할 키입니다.
	EncryptKey []byte `json:"-"`
	// EncryptionKeyRotationDuration은 암호화 키 회전 주기입니다.
	EncryptionKeyRotationDuration time.Duration `json:"encryptionKeyRotationDuration"`
	// GCInterval은 가비지 컬렉션 실행 주기입니다.
	GCInterval time.Duration `json:"gcInterval"`
	// GCDiscardRatio는 GC를 실행할 데이터 폐기 비율입니다.
	GCDiscardRatio float64 `json:"gcRatio"`
	// InMemory는 DB를 메모리 내에서만 운용할지 여부입니다.
	InMemory bool `json:"inMemory"`
	// Logger 로거 인스턴스입니다.
	Logger *log.Logger `json:"-"`
}

// Options는 Config를 기반으로 BadgerDB의 실행 옵션을 생성합니다.
func (cfg *Config) Options() badger.Options {
	if cfg.Path == "" {
		// 경로가 없으면 강제로 In-memory 모드로 동작합니다.
		cfg.InMemory = true
	}
	if cfg.EncryptKey == nil {
		var encryptKey []byte
		var err error
		if cfg.InMemory {
			encryptKey, err = randomSecretKey(DefaultSecretKeySize)
		} else {
			secretFile := filepath.Join(cfg.Path, DefaultSecretFilename)
			encryptKey, err = getEncryptionKey(secretFile)
			if errors.Is(err, os.ErrNotExist) {
				encryptKey, err = GenerateEncryptionKey(secretFile, DefaultSecretKeySize)
			}
		}
		if err == nil {
			cfg.EncryptKey = encryptKey
		}
	}
	if cfg.CacheSize == 0 {
		cfg.CacheSize = DefaultIndexCacheSize
	}
	if cfg.BlockCacheSize == 0 {
		cfg.BlockCacheSize = DefaultBlockCacheSize
	}
	if cfg.EncryptionKeyRotationDuration == 0 {
		cfg.EncryptionKeyRotationDuration = time.Hour * 24
	}

	return badger.DefaultOptions(cfg.Path).
		WithInMemory(cfg.InMemory).
		WithEncryptionKey(cfg.EncryptKey).
		WithEncryptionKeyRotationDuration(cfg.EncryptionKeyRotationDuration).
		WithIndexCacheSize(cfg.CacheSize * MiB).
		WithBlockCacheSize(cfg.BlockCacheSize * MiB)
}

// BadgerVFS는 BadgerDB를 백엔드로 사용하는 VFS 구현체입니다.
type BadgerVFS struct {
	mu                  sync.RWMutex
	options             badger.Options
	failed              error
	ctx                 context.Context
	cancel              context.CancelFunc
	once                sync.Once
	db                  *badger.DB
	logger              *log.Logger
	path                string
	key                 []byte
	keyRotationDuration time.Duration
}

// New는 주어진 설정을 바탕으로 새로운 BadgerVFS 인스턴스를 생성합니다.
func New(cfg *Config) (*BadgerVFS, error) {
	if cfg.Path != "" {
		if err := recoverRotation(cfg.Path); err != nil {
			return nil, err
		}
	}
	opts := cfg.Options()
	if cfg.EncryptKey == nil {
		return nil, fmt.Errorf("could not initialize encryption key for %s", cfg.Path)
	}
	db, err := badger.Open(opts)
	if err != nil {
		return nil, err
	}

	if cfg.Logger == nil {
		cfg.Logger = log.Default()
	}

	if cfg.Context == nil {
		cfg.Context = context.Background()
	}

	ctx, cancel := context.WithCancel(cfg.Context)

	bvfs := &BadgerVFS{
		ctx:                 ctx,
		cancel:              cancel,
		db:                  db,
		options:             opts,
		logger:              cfg.Logger,
		path:                cfg.Path,
		key:                 cfg.EncryptKey,
		keyRotationDuration: cfg.EncryptionKeyRotationDuration,
	}

	if cfg.GCInterval > 0 {
		if cfg.GCDiscardRatio == 0 {
			cfg.GCDiscardRatio = 0.5 // badger 권장값 0.5
		}
		go bvfs.runGC(cfg.GCInterval, cfg.GCDiscardRatio)
	}

	return bvfs, nil
}

// DB는 내부 BadgerDB 인스턴스를 반환합니다.
func (bvfs *BadgerVFS) DB() *badger.DB {
	return bvfs.db
}

// List는 지정된 경로의 하위 파일 및 디렉토리 목록을 반환합니다.
func (bvfs *BadgerVFS) List(path string) ([]vfs.Meta, error) {
	bvfs.mu.RLock()
	defer bvfs.mu.RUnlock()
	if bvfs.failed != nil {
		return nil, bvfs.failed
	}

	path = strings.TrimSpace(path)
	if path == "" {
		path = vfs.Root
	}
	if !strings.HasSuffix(path, "/") {
		path += "/"
	}

	metaKey := makeKey(prefixMeta, []byte(path))
	list := make([]vfs.Meta, 0)
	err := bvfs.db.View(func(txn *badger.Txn) error {
		if path != vfs.Root {
			if _, err := txn.Get(metaKey); errors.Is(err, badger.ErrKeyNotFound) {
				return vfs.ErrNotFound
			} else if err != nil {
				return err
			}
		}
		opts := badger.DefaultIteratorOptions
		opts.Prefix = metaKey
		opts.PrefetchValues = false
		it := txn.NewIterator(opts)
		defer it.Close()

		for it.Seek(metaKey); it.ValidForPrefix(metaKey); {
			item := it.Item()
			key := item.Key()
			subpath := key[len(metaKey):]
			if len(subpath) == 0 {
				it.Next()
				continue
			}
			if slash := bytes.IndexByte(subpath, '/'); slash >= 0 && slash < len(subpath)-1 {
				// 하위 경로의 '/' 다음 바이트인 '0'부터 탐색한다.
				next := bytes.Clone(key[:len(metaKey)+slash+1])
				next[len(next)-1]++
				it.Seek(next)
				continue
			}

			im, err := getMeta(item)
			if err != nil {
				return err
			}
			list = append(list, im.Meta)
			it.Next()
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	bvfs.logger.Debug().Str("path", path).Int("count", len(list)).Msg("List")

	return list, err
}

// Open은 지정된 ID의 파일을 열고 vfs.File 인스턴스를 반환합니다.
func (bvfs *BadgerVFS) Open(id uuid.UUID) (*vfs.File, error) {
	bvfs.mu.RLock()
	defer bvfs.mu.RUnlock()
	if bvfs.failed != nil {
		return nil, bvfs.failed
	}

	var im internalMeta
	var reader io.ReadCloser

	err := bvfs.db.View(func(txn *badger.Txn) error {
		metaItem, internalErr := findMetaItemByID(txn, id)
		if internalErr != nil {
			return internalErr
		}

		im, internalErr = getMeta(metaItem)
		return internalErr
	})
	if err != nil {
		return nil, err
	}

	if !im.IsDir {
		// Use internalID for data access
		// If internalID is nil (legacy or dir), it will fall back to meta.ID inside getMeta logic but for safety check
		if im.InternalID == uuid.Nil() {
			im.InternalID = im.ID
		}
		idBytes := im.InternalID[:]
		reader = &blobReader{
			vfs:  bvfs,
			id:   idBytes,
			size: im.Size,
		}
	}

	bvfs.logger.Debug().Str("ID", im.ID.String()).Str("Path", im.Path).Msg("Open")

	return vfs.NewFile(&im.Meta, reader), nil
}

// Create은 지정된 경로에 새로운 파일을 생성하고 데이터를 저장합니다.
func (bvfs *BadgerVFS) Create(path string, r io.Reader) (vfs.Meta, error) {
	bvfs.mu.RLock()
	defer bvfs.mu.RUnlock()
	if bvfs.failed != nil {
		return vfs.Meta{}, bvfs.failed
	}

	if path == vfs.Root {
		return vfs.Meta{}, vfs.ErrInvalidPath
	}

	path = strings.TrimSpace(path)
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}

	id := uuid.NewV4()
	// For new file, Public ID and Internal ID are both new and distinct
	// specific internalID is generated for data storage
	internalID := uuid.NewV4()

	internalIDBytes := internalID[:]

	var meta vfs.Meta
	err := bvfs.writeChunks(internalIDBytes, r, func(txn *badger.Txn, size int64) error {
		parentDir := getParentPath(path)
		if parentDir != vfs.Root {
			parentMeta, internalErr := findByPath(txn, parentDir)
			if internalErr != nil {
				return internalErr
			}
			if !parentMeta.IsDir {
				return vfs.ErrNotDir
			}
		}

		metaKey := makeKey(prefixMeta, []byte(path))
		if _, internalErr := txn.Get(metaKey); internalErr == nil {
			return vfs.ErrAlreadyExists
		} else if !errors.Is(internalErr, badger.ErrKeyNotFound) {
			return internalErr
		}

		meta = vfs.Meta{
			ID:        id,
			Path:      path,
			Name:      filepath.Base(path),
			Extension: extractExtension(path),
			IsDir:     false,
			Size:      size,
			Modified:  time.Now(),
		}

		im := internalMeta{
			Meta:       meta,
			InternalID: internalID,
		}

		if internalErr := setMeta(txn, metaKey, &im); internalErr != nil {
			return internalErr
		}

		idBytes := id[:]
		indexKey := makeKey(prefixIndex, idBytes)
		if internalErr := txn.Set(indexKey, []byte(path)); internalErr != nil {
			return internalErr
		}
		return nil
	})
	if err != nil {
		return vfs.Meta{}, errors.Join(err, bvfs.deleteChunks(internalIDBytes))
	}

	bvfs.logger.Debug().Str("ID", meta.ID.String()).Str("Path", meta.Path).Msg("Create")

	return meta, nil
}

// Write는 기존 파일의 내용을 덮어씁니다. (Atomic Swap 방식)
func (bvfs *BadgerVFS) Write(id uuid.UUID, r io.Reader) (vfs.Meta, error) {
	bvfs.mu.RLock()
	defer bvfs.mu.RUnlock()
	if bvfs.failed != nil {
		return vfs.Meta{}, bvfs.failed
	}

	var im internalMeta
	var oldInternalID uuid.UUID

	idBytes := id[:]

	// 1. Generate New Internal ID
	newInternalID := uuid.NewV4()
	newInternalIDBytes := newInternalID[:]

	err := bvfs.writeChunks(newInternalIDBytes, r, func(txn *badger.Txn, size int64) error {
		indexKey := makeKey(prefixIndex, idBytes)
		item, getErr := txn.Get(indexKey)
		if getErr != nil {
			if errors.Is(getErr, badger.ErrKeyNotFound) {
				return vfs.ErrNotFound
			}
			return getErr
		}

		var path string
		getValueErr := item.Value(func(v []byte) error {
			path = string(v)
			return nil
		})
		if getValueErr != nil {
			return getValueErr
		}

		metaKey := makeKey(prefixMeta, []byte(path))
		metaItem, getMetaErr := txn.Get(metaKey)
		if getMetaErr != nil {
			if errors.Is(getMetaErr, badger.ErrKeyNotFound) {
				return vfs.ErrNotFound
			}
			return getMetaErr
		}

		// Get current meta and old internal ID
		im, getMetaErr = getMeta(metaItem)
		if getMetaErr != nil {
			return getMetaErr
		}

		if im.IsDir {
			return vfs.ErrAlreadyExists
		}

		// Update fields
		im.Size = size
		im.Modified = time.Now()
		oldInternalID = im.InternalID
		im.InternalID = newInternalID

		// Save with NEW Internal ID
		return setMeta(txn, metaKey, &im)
	})
	if err != nil {
		// New chunks are garbage now if update failed
		_ = bvfs.deleteChunks(newInternalIDBytes)
		return vfs.Meta{}, err
	}

	// 4. Delete Old Chunks (Best Effort / Cleanup)
	// If this fails, we have orphan chunks but data is consistent.
	if oldInternalID != uuid.Nil() {
		oldIDBytes := oldInternalID[:]
		if err := bvfs.deleteChunks(oldIDBytes); err != nil {
			return vfs.Meta{}, err
		}
	}

	bvfs.logger.Debug().Str("ID", im.ID.String()).Str("Path", im.Path).Msg("Write")

	return im.Meta, nil
}

// 작은 파일은 기존 청크 키를 메타데이터와 같은 트랜잭션에 저장한다.
// 복사는 상위 트랜잭션이 메타데이터를 관리하므로 청크만 별도 배치에 쓴다.
func (bvfs *BadgerVFS) writeChunks(id []byte, r io.Reader, commit func(*badger.Txn, int64) error) error {
	bufPtr := bufPool.Get().(*[]byte)
	defer bufPool.Put(bufPtr)
	buf := *bufPtr

	n, err := readChunk(r, buf)
	if err != nil {
		return err
	}
	if n < len(buf) && commit != nil {
		return bvfs.db.Update(func(txn *badger.Txn) error {
			if n > 0 {
				if err := txn.Set(makeChunkKey(id, 0), bytes.Clone(buf[:n])); err != nil {
					return err
				}
			}
			return commit(txn, int64(n))
		})
	}

	wb := bvfs.db.NewWriteBatch()
	defer wb.Cancel()
	var size int64
	for seq := uint32(0); n > 0; seq++ {
		// 배치가 완료되기 전에 다음 청크가 버퍼를 덮어쓴다.
		if err := wb.Set(makeChunkKey(id, seq), bytes.Clone(buf[:n])); err != nil {
			return err
		}
		size += int64(n)
		if n < len(buf) {
			break
		}
		n, err = readChunk(r, buf)
		if err != nil {
			return err
		}
	}
	if err := wb.Flush(); err != nil {
		return err
	}
	if commit == nil {
		return nil
	}
	return bvfs.db.Update(func(txn *badger.Txn) error { return commit(txn, size) })
}

// 입력이 직접 반환한 ErrUnexpectedEOF를 정상적인 마지막 청크와 구분한다.
func readChunk(r io.Reader, buf []byte) (int, error) {
	n := 0
	for n < len(buf) {
		k, err := r.Read(buf[n:])
		n += k
		if err == io.EOF {
			break
		}
		if err != nil {
			return n, err
		}
	}
	return n, nil
}

func (bvfs *BadgerVFS) deleteChunks(id []byte) error {
	return bvfs.db.Update(func(txn *badger.Txn) error {
		return deleteChunks(txn, id)
	})
}

// WriteComments는 지정된 ID의 파일 또는 디렉토리에 설명을 추가합니다.
func (bvfs *BadgerVFS) WriteComments(id uuid.UUID, comments string) (vfs.Meta, error) {
	bvfs.mu.RLock()
	defer bvfs.mu.RUnlock()
	if bvfs.failed != nil {
		return vfs.Meta{}, bvfs.failed
	}

	var im internalMeta

	err := bvfs.db.Update(func(txn *badger.Txn) error {
		metaItem, internalErr := findMetaItemByID(txn, id)
		if internalErr != nil {
			return internalErr
		}

		im, internalErr = getMeta(metaItem)
		if internalErr != nil {
			return internalErr
		}

		im.Comments = comments
		metaKey := makeKey(prefixMeta, []byte(im.Path))
		// Preserve internalID
		return setMeta(txn, metaKey, &im)
	})
	if err != nil {
		return vfs.Meta{}, err
	}

	bvfs.logger.Debug().Str("ID", im.ID.String()).Str("Path", im.Path).Msg("WriteComments")

	return im.Meta, nil
}

// Delete는 지정된 ID의 파일 또는 디렉토리(및 그 하위 항목)를 삭제합니다.
func (bvfs *BadgerVFS) Delete(id uuid.UUID) error {
	bvfs.mu.RLock()
	defer bvfs.mu.RUnlock()
	if bvfs.failed != nil {
		return bvfs.failed
	}

	return bvfs.db.Update(func(txn *badger.Txn) error {
		metaItem, internalErr := findMetaItemByID(txn, id)
		if internalErr != nil {
			return internalErr
		}

		var im internalMeta
		im, internalErr = getMeta(metaItem)
		if internalErr != nil {
			return internalErr
		}

		// If directory, we need to delete all descendants too.
		// We can do this by scanning for the prefix.
		if im.IsDir {
			prefix := im.Path
			if !strings.HasSuffix(prefix, "/") {
				prefix += "/"
			}

			it := txn.NewIterator(badger.DefaultIteratorOptions)
			defer it.Close()

			seekKey := makeKey(prefixMeta, []byte(prefix))
			var itemsToDelete []internalMeta

			// Collect all items (self + descendants)
			for it.Seek(seekKey); it.ValidForPrefix(seekKey); it.Next() {
				m, err := getMeta(it.Item())
				if err != nil {
					return err
				}
				itemsToDelete = append(itemsToDelete, m)
			}

			if err := deleteItems(txn, itemsToDelete); err != nil {
				return err
			}
		} else {
			err := deleteItem(txn, &im)
			if err != nil {
				return err
			}
		}

		bvfs.logger.Debug().Str("ID", im.ID.String()).Str("Path", im.Path).Msg("Delete")
		return nil
	})
}

// Mkdir은 새로운 디렉토리를 생성합니다.
func (bvfs *BadgerVFS) Mkdir(path string) (vfs.Meta, error) {
	bvfs.mu.RLock()
	defer bvfs.mu.RUnlock()
	if bvfs.failed != nil {
		return vfs.Meta{}, bvfs.failed
	}

	path = strings.TrimSpace(path)
	if path == "" || path == "/" {
		return vfs.Meta{}, vfs.ErrInvalidPath
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	if !strings.HasSuffix(path, "/") {
		path += "/"
	}

	var im internalMeta
	err := bvfs.db.Update(func(txn *badger.Txn) error {
		parentDir := getParentPath(path)
		if parentDir != vfs.Root {
			parentMeta, internalErr := findByPath(txn, parentDir)
			if internalErr != nil {
				return internalErr
			}
			if !parentMeta.IsDir {
				return vfs.ErrNotDir
			}
		}

		// 존재하는지 확인
		_, internalErr := txn.Get([]byte("meta:" + path))
		if internalErr == nil {
			return vfs.ErrAlreadyExists
		}

		newUUID := uuid.NewV4()

		meta := vfs.Meta{
			ID:       newUUID,
			Path:     path,
			Name:     filepath.Base(strings.TrimSuffix(path, "/")),
			IsDir:    true,
			Size:     0,
			Modified: time.Now(),
		}

		im = internalMeta{
			Meta:       meta,
			InternalID: uuid.Nil(),
		}

		metaKey := makeKey(prefixMeta, []byte(im.Path))
		internalErr = setMeta(txn, metaKey, &im) // Dir has no internal ID for data
		if internalErr != nil {
			return internalErr
		}

		idBytes := im.ID[:]
		indexKey := makeKey(prefixIndex, idBytes)
		internalErr = txn.Set(indexKey, []byte(path))
		if internalErr != nil {
			return internalErr
		}
		return nil
	})
	if err != nil {
		return vfs.Meta{}, err
	}

	bvfs.logger.Debug().Str("ID", im.ID.String()).Str("Path", im.Path).Msg("Mkdir")

	return im.Meta, nil
}

// StatByPath는 경로를 통해 파일 또는 디렉토리의 메타데이터를 조회합니다.
func (bvfs *BadgerVFS) StatByPath(p string) (vfs.Meta, error) {
	bvfs.mu.RLock()
	defer bvfs.mu.RUnlock()
	if bvfs.failed != nil {
		return vfs.Meta{}, bvfs.failed
	}

	if p == vfs.Root {
		return vfs.Meta{}, vfs.ErrInvalidPath
	}
	p = strings.TrimSpace(p)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}

	var im internalMeta
	var internalErr error
	err := bvfs.db.View(func(txn *badger.Txn) error {
		im, internalErr = findByPath(txn, p)
		if internalErr != nil {
			return internalErr
		}
		return nil
	})

	return im.Meta, err
}

// Stat은 ID를 통해 파일 또는 디렉토리의 메타데이터를 조회합니다.
func (bvfs *BadgerVFS) Stat(id uuid.UUID) (vfs.Meta, error) {
	bvfs.mu.RLock()
	defer bvfs.mu.RUnlock()
	if bvfs.failed != nil {
		return vfs.Meta{}, bvfs.failed
	}

	var path string
	var im internalMeta
	err := bvfs.db.View(func(txn *badger.Txn) error {
		idBytes := id[:]
		indexKey := makeKey(prefixIndex, idBytes)
		pathItem, internalErr := txn.Get(indexKey)
		if internalErr != nil {
			if errors.Is(internalErr, badger.ErrKeyNotFound) {
				return vfs.ErrNotFound
			}
			return internalErr
		}

		internalErr = pathItem.Value(func(val []byte) error {
			path = string(val)
			return nil
		})
		if internalErr != nil {
			return internalErr
		}

		metaKey := makeKey(prefixMeta, []byte(path))
		item, internalErr := txn.Get(metaKey)
		if internalErr != nil {
			if errors.Is(internalErr, badger.ErrKeyNotFound) {
				return vfs.ErrNotFound
			}
			return internalErr
		}
		im, internalErr = getMeta(item)
		return internalErr
	})
	if err != nil {
		return vfs.Meta{}, err
	}

	bvfs.logger.Debug().Str("ID", im.ID.String()).Str("Path", im.Path).Msg("Stat")

	return im.Meta, nil
}

// Move는 파일 또는 디렉토리를 새로운 경로로 이동시킵니다.
func (bvfs *BadgerVFS) Move(id uuid.UUID, dst string, replaceID ...uuid.UUID) (vfs.Meta, error) {
	bvfs.mu.RLock()
	defer bvfs.mu.RUnlock()
	if bvfs.failed != nil {
		return vfs.Meta{}, bvfs.failed
	}

	dst = strings.TrimSpace(dst)
	if !strings.HasPrefix(dst, "/") {
		dst = "/" + dst
	}

	var im internalMeta
	err := bvfs.db.Update(func(txn *badger.Txn) error {
		item, internalErr := findMetaItemByID(txn, id)
		if internalErr != nil {
			return internalErr
		}

		im, internalErr = getMeta(item)
		if internalErr != nil {
			return internalErr
		}

		dst, internalErr = vfs.TransferPath(im.Meta, dst)
		if internalErr != nil {
			return internalErr
		}
		if err := prepareTransfer(txn, dst, replaceID); err != nil {
			return err
		}

		oldPath := im.Path

		// Move the directory/file itself
		if err := moveItem(txn, &im, dst); err != nil {
			return err
		}

		// If directory, move children recursively
		if im.IsDir {
			if err := moveChildren(txn, oldPath, dst); err != nil {
				return err
			}
		}

		return nil
	})
	if err != nil {
		return vfs.Meta{}, err
	}

	bvfs.logger.Debug().Str("ID", im.ID.String()).Str("OldPath", im.Path).Str("NewPath", dst).Msg("Move")

	return im.Meta, nil
}

// Copy는 파일 또는 디렉토리를 새로운 경로로 복사합니다.
func (bvfs *BadgerVFS) Copy(id uuid.UUID, dst string, replaceID ...uuid.UUID) (vfs.Meta, error) {
	bvfs.mu.RLock()
	defer bvfs.mu.RUnlock()
	if bvfs.failed != nil {
		return vfs.Meta{}, bvfs.failed
	}

	if len(replaceID) == 0 {
		replaceID = []uuid.UUID{uuid.Nil()}
	}
	var result vfs.Meta
	var chunks []uuid.UUID
	err := bvfs.db.Update(func(txn *badger.Txn) error {
		item, err := findMetaItemByID(txn, id)
		if err != nil {
			return err
		}
		src, err := getMeta(item)
		if err != nil {
			return err
		}
		dst, err = vfs.TransferPath(src.Meta, dst)
		if err != nil {
			return err
		}
		if err := prepareTransfer(txn, dst, replaceID); err != nil {
			return err
		}
		items, err := transferItems(txn, src)
		if err != nil {
			return err
		}
		for _, original := range items {
			copied := original
			copied.ID = uuid.NewV4()
			copied.InternalID = uuid.NewV4()
			copied.Path = dst + strings.TrimPrefix(original.Path, src.Path)
			copied.Name = filepath.Base(strings.TrimSuffix(copied.Path, "/"))
			copied.Extension = strings.TrimPrefix(filepath.Ext(copied.Name), ".")
			copied.Modified = time.Now()
			if !copied.IsDir {
				chunks = append(chunks, copied.InternalID)
				reader := &blobReader{vfs: bvfs, id: original.InternalID[:], size: original.Size}
				if err := bvfs.writeChunks(copied.InternalID[:], lockedBlobReader{reader}, nil); err != nil {
					return err
				}
			}
			if err := setMeta(txn, makeKey(prefixMeta, []byte(copied.Path)), &copied); err != nil {
				return err
			}
			if err := txn.Set(makeKey(prefixIndex, copied.ID[:]), []byte(copied.Path)); err != nil {
				return err
			}
			if original.ID == id {
				result = copied.Meta
			}
		}
		return nil
	})
	if err != nil {
		for _, id := range chunks {
			err = errors.Join(err, bvfs.deleteChunks(id[:]))
		}
		return vfs.Meta{}, err
	}
	return result, nil
}

// transferItems는 디렉터리 자체를 포함한 복사 및 교체 대상을 수집합니다.
func transferItems(txn *badger.Txn, root internalMeta) ([]internalMeta, error) {
	items := []internalMeta{root}
	if !root.IsDir {
		return items, nil
	}
	it := txn.NewIterator(badger.DefaultIteratorOptions)
	defer it.Close()
	prefix := makeKey(prefixMeta, []byte(root.Path))
	for it.Seek(prefix); it.ValidForPrefix(prefix); it.Next() {
		item, err := getMeta(it.Item())
		if err != nil {
			return nil, err
		}
		if item.ID != root.ID {
			items = append(items, item)
		}
	}
	return items, nil
}

// prepareTransfer는 동일 트랜잭션에서 충돌을 검사하고 교체할 항목을 제거합니다.
func prepareTransfer(txn *badger.Txn, dst string, replaceID []uuid.UUID) error {
	target, err := findByPath(txn, strings.TrimSuffix(dst, "/"))
	if errors.Is(err, vfs.ErrNotFound) {
		return vfs.CheckReplacement(nil, replaceID)
	}
	if err != nil {
		return err
	}
	if err := vfs.CheckReplacement(&target.Meta, replaceID); err != nil {
		return err
	}
	items, err := transferItems(txn, target)
	if err != nil {
		return err
	}
	return deleteItems(txn, items)
}

// Close는 VFS 드라이버를 안전하게 종료합니다. (진행 중인 GC 중단 및 DB 연결 종료)
func (bvfs *BadgerVFS) Close() error {
	// 백그라운드 GC 고루틴을 중단합니다.
	bvfs.cancel()
	return bvfs.close()
}

// Backup은 지정된 시점 이후의 데이터를 기록 스트림으로 백업합니다.
func (bvfs *BadgerVFS) Backup(w io.Writer, since uint64) (uint64, error) {
	bvfs.mu.RLock()
	defer bvfs.mu.RUnlock()
	if bvfs.failed != nil {
		return 0, bvfs.failed
	}

	return bvfs.db.Backup(w, since)
}

// Load는 백업 스트림으로부터 데이터를 복구합니다.
func (bvfs *BadgerVFS) Load(r io.Reader, maxPendingWrites int) error {
	bvfs.mu.Lock()
	defer bvfs.mu.Unlock()
	if bvfs.failed != nil {
		return bvfs.failed
	}

	return bvfs.db.Load(r, maxPendingWrites)
}

// Tree는 지정된 경로 이하의 파일 시스템 구조를 트리 형태로 반환합니다.
func (bvfs *BadgerVFS) Tree(targetPath string) (*vfs.TreeNode, error) {
	bvfs.mu.RLock()
	defer bvfs.mu.RUnlock()
	if bvfs.failed != nil {
		return nil, bvfs.failed
	}

	targetPath = strings.TrimSpace(targetPath)
	if targetPath == "" {
		targetPath = vfs.Root
	}
	if !strings.HasPrefix(targetPath, "/") {
		targetPath = "/" + targetPath
	}
	if !strings.HasSuffix(targetPath, "/") {
		targetPath += "/"
	}

	var rootNode *vfs.TreeNode
	nodes := make(map[string]*vfs.TreeNode)
	if targetPath == vfs.Root {
		// 1. 가상 루트 우선 생성 (DB에 / 엔트리가 없어도 응답 가능하도록 함)
		rootNode = &vfs.TreeNode{
			Meta: vfs.Meta{
				Path:  targetPath,
				Name:  filepath.Base(strings.TrimSuffix(targetPath, "/")),
				IsDir: true,
			},
			Children: nil,
		}
		nodes[vfs.Root] = rootNode
	}

	err := bvfs.db.View(func(txn *badger.Txn) error {
		metaKey := makeKey(prefixMeta, []byte(targetPath))
		opts := badger.DefaultIteratorOptions
		opts.Prefix = metaKey
		it := txn.NewIterator(opts)
		defer it.Close()

		for it.Seek(metaKey); it.ValidForPrefix(metaKey); it.Next() {
			im, internalErr := getMeta(it.Item())
			if internalErr != nil {
				return internalErr
			}

			node := &vfs.TreeNode{
				Meta:     im.Meta,
				Children: nil,
			}
			nodes[im.Path] = node

			// 1. 루트 노드 결정
			if im.Path == targetPath {
				rootNode = node
				continue
			}

			// 2. 부모 경로 찾기 (디렉토리 접미사 / 고려)
			parentPath := getParentPath(im.Path)

			// 3. 연결 시도
			if parent, exists := nodes[parentPath]; exists {
				parent.Children = append(parent.Children, node)
			} else if rootNode != nil {
				// 부모가 맵에 없으면(예: targetPath의 바로 아래 자식들)
				// rootNode에 직접 연결
				rootNode.Children = append(rootNode.Children, node)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if rootNode == nil {
		return nil, vfs.ErrNotFound
	}

	return rootNode, nil
}

// Rotate는 데이터 암호화 키를 새 키로 교체합니다.
func (bvfs *BadgerVFS) Rotate(newKey []byte) error {
	bvfs.mu.Lock()
	defer bvfs.mu.Unlock()
	if bvfs.failed != nil {
		return bvfs.failed
	}
	if bvfs.options.InMemory {
		return vfs.ErrNotSupported
	}
	switch len(newKey) {
	case 16, 24, 32: //nolint:mnd // AES에서 지원하는 키 길이입니다.
	default:
		return badger.ErrInvalidEncryptionKey
	}
	if bytes.Equal(newKey, bvfs.key) {
		return nil
	}
	return bvfs.rotate(newKey)
}

// Badger manage

// AllKeys는 데이터베이스에 저장된 모든 키 목록을 반환합니다.
func (bvfs *BadgerVFS) AllKeys() ([]string, error) {
	return bvfs.AllKeysByPrefix("")
}

// AllKeysByPrefix는 지정된 접두사로 시작하는 모든 키 목록을 반환합니다.
func (bvfs *BadgerVFS) AllKeysByPrefix(prefix string) ([]string, error) {
	bvfs.mu.RLock()
	defer bvfs.mu.RUnlock()
	if bvfs.failed != nil {
		return nil, bvfs.failed
	}

	keys := make([]string, 0)
	opts := badger.DefaultIteratorOptions
	opts.PrefetchValues = false
	opts.Prefix = []byte(prefix)
	err := bvfs.db.View(func(txn *badger.Txn) error {
		it := txn.NewIterator(opts)
		defer it.Close()
		for it.Seek(opts.Prefix); it.ValidForPrefix(opts.Prefix); it.Next() {
			keys = append(keys, string(it.Item().Key()))
		}
		return nil
	})
	return keys, err
}

type Stats struct {
	Count int   `json:"count"`
	Size  int64 `json:"size"`
}

// Stats는 접두사(prefix)별 아이템 개수 및 용량 통계를 반환합니다.
func (bvfs *BadgerVFS) Stats() (map[string]Stats, error) {
	bvfs.mu.RLock()
	defer bvfs.mu.RUnlock()
	if bvfs.failed != nil {
		return nil, bvfs.failed
	}

	stats := make(map[string]Stats)

	err := bvfs.db.View(func(txn *badger.Txn) error {
		opts := badger.DefaultIteratorOptions
		opts.PrefetchValues = false // 값은 순회하지 않으므로 성능을 위해 프리패치 비활성화
		it := txn.NewIterator(opts)
		defer it.Close()
		for it.Rewind(); it.Valid(); it.Next() {
			item := it.Item()
			key := item.Key()

			var prefixName string
			if strings.HasPrefix(string(key), string(prefixMeta)) {
				prefixName = "meta"
			} else if strings.HasPrefix(string(key), string(prefixBlob)) {
				prefixName = "blob"
			} else if strings.HasPrefix(string(key), string(prefixIndex)) {
				prefixName = "index"
			} else {
				prefixName = "other"
			}

			s := stats[prefixName]
			s.Count++
			s.Size += int64(len(key)) + item.ValueSize()
			stats[prefixName] = s
		}
		return nil
	})

	return stats, err
}

func (bvfs *BadgerVFS) close() error {
	bvfs.mu.Lock()
	defer bvfs.mu.Unlock()

	var err error

	bvfs.once.Do(func() {
		bvfs.logger.Info().Msg("Closing Badger VFS")

		badgerErr := bvfs.db.Close()
		bvfs.failed = badger.ErrDBClosed
		if badgerErr != nil {
			bvfs.logger.Error().Err(badgerErr).Msg("Close Badger VFS error")
			err = errors.Join(err, badgerErr)
		}
	})

	return err
}

// runGC는 백그라운드에서 주기적으로 가비지 컬렉션을 실행하여 저장 공간을 최적화합니다.
func (bvfs *BadgerVFS) runGC(gcInterval time.Duration, gcRatio float64) {
	ticker := time.NewTicker(gcInterval)

	defer ticker.Stop()

	bvfs.logger.Debug().Msg("started GC ticker")

	for {
		select {
		case <-bvfs.ctx.Done():
			bvfs.logger.Debug().Msg("stopped GC ticker")
			// 상위 컨텍스트가 종료될 경우, BadgerVFS도 종료
			bvfs.close()
			return
		case <-ticker.C:
			bvfs.mu.RLock()
			var err error
			if bvfs.failed == nil {
				err = bvfs.db.RunValueLogGC(gcRatio)
			}
			bvfs.mu.RUnlock()
			if errors.Is(err, badger.ErrNoRewrite) {
				bvfs.logger.Debug().Msg("skip run GC")
			} else if err != nil {
				bvfs.logger.Error().Err(err).Msg("run GC error")
			} else {
				bvfs.logger.Debug().Msg("completed run GC")
			}
		}
	}
}

// internalMeta는 VFS 메타데이터에 실제 데이터 저장용 내부 ID를 포함한 확장 구조체입니다.
type internalMeta struct {
	vfs.Meta
	InternalID uuid.UUID `json:"internalId,omitempty"`
}

// blobReader는 BadgerDB에 분할 저장된 청크들을 순차적으로 읽기 위한 Reader입니다.
type blobReader struct {
	vfs            *BadgerVFS
	id             []byte
	size           int64
	offset         int64
	cachedChunk    []byte
	cachedChunkIdx uint32
}

func (br *blobReader) Read(p []byte) (n int, err error) {
	br.vfs.mu.RLock()
	defer br.vfs.mu.RUnlock()
	return br.readLocked(p)
}

// lockedBlobReader는 Copy가 이미 보유한 읽기 잠금을 중복 획득하지 않습니다.
type lockedBlobReader struct{ *blobReader }

func (br lockedBlobReader) Read(p []byte) (int, error) { return br.readLocked(p) }

func (br *blobReader) readLocked(p []byte) (n int, err error) {
	if br.vfs.failed != nil {
		return 0, br.vfs.failed
	}

	if br.offset >= br.size {
		return 0, io.EOF
	}

	toRead := int64(len(p))
	if br.offset+toRead > br.size {
		toRead = br.size - br.offset
	}

	read := 0
	for read < int(toRead) {
		chunkIdxInt64 := br.offset / ChunkSize
		// overflow check
		if chunkIdxInt64 < 0 || chunkIdxInt64 > math.MaxUint32 {
			return read, errors.New("badger: offset out of range")
		}
		chunkIdx := uint32(chunkIdxInt64)
		chunkOffset := int(br.offset % ChunkSize)

		// 캐시된 청크가 없거나 인덱스가 다르면 로드
		if br.cachedChunk == nil || br.cachedChunkIdx != chunkIdx {
			direct := 0
			err := br.vfs.db.View(func(txn *badger.Txn) error {
				key := makeChunkKey(br.id, chunkIdx)
				item, err := txn.Get(key)
				if err != nil {
					return err
				}
				return item.Value(func(val []byte) error {
					// 청크 끝까지 읽는 경우 트랜잭션 안에서 호출자 버퍼로 바로 복사한다.
					if chunkOffset < len(val) && len(val)-chunkOffset <= int(toRead)-read {
						direct = copy(p[read:], val[chunkOffset:])
						return nil
					}
					br.cachedChunk = append(br.cachedChunk[:0], val...)
					return nil
				})
			})
			if err != nil {
				return read, err
			}
			if direct > 0 {
				read += direct
				br.offset += int64(direct)
				continue
			}
			br.cachedChunkIdx = chunkIdx
		}

		if chunkOffset >= len(br.cachedChunk) {
			return read, errors.New("badger: invalid chunk data")
		}

		n := copy(p[read:], br.cachedChunk[chunkOffset:])
		read += n
		br.offset += int64(n)
	}
	return read, nil
}

func (br *blobReader) Seek(offset int64, whence int) (int64, error) {
	var abs int64
	switch whence {
	case io.SeekStart:
		abs = offset
	case io.SeekCurrent:
		abs = br.offset + offset
	case io.SeekEnd:
		abs = br.size + offset
	default:
		return 0, errors.New("badger: invalid whence")
	}

	if abs < 0 {
		return 0, errors.New("badger: negative position")
	}

	br.offset = abs
	return abs, nil
}

func (br *blobReader) Close() error {
	br.cachedChunk = nil
	return nil
}
