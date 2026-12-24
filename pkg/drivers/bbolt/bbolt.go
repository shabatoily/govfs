// Package bbolt는 bbolt 파일을 사용하는 VFS 드라이버를 제공합니다.
package bbolt

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
	"uuid"

	vfs "github.com/shabatoily/govfs"
	bolt "go.etcd.io/bbolt"
)

const (
	// DefaultTimeout은 기본 DB 파일 잠금 대기 시간입니다.
	DefaultTimeout time.Duration = time.Second
	// DefaultInitialMmapSize는 bbolt의 자동 매핑 크기를 사용합니다.
	DefaultInitialMmapSize = 0
	// DefaultFreelistType은 기본 빈 페이지 관리 방식입니다.
	DefaultFreelistType             = bolt.FreelistArrayType
	defaultFileMode     os.FileMode = 0o600
	dbDirMode           os.FileMode = 0o700
)

var (
	metaBucket  = []byte("meta")
	indexBucket = []byte("index")
	dataBucket  = []byte("data")
)

// Config는 bbolt 드라이버의 설정을 정의합니다.
type Config struct {
	Context context.Context `json:"-"`
	// Path는 bbolt DB 파일의 경로입니다.
	Path string `json:"path"`
	// Timeout은 DB 파일 잠금 대기 시간입니다. 0이면 기본값 1초를 사용합니다.
	Timeout time.Duration `json:"timeout"`
	// InitialMmapSize는 초기 메모리 매핑 크기(바이트)입니다. 0이면 bbolt 기본값을 사용합니다.
	InitialMmapSize int `json:"initialMmapSize"`
	// FreelistType은 빈 페이지 관리 방식입니다. 빈 값이면 array를 사용합니다.
	FreelistType bolt.FreelistType `json:"freelistType"`
	// NoFreelistSync는 빈 페이지 목록의 디스크 기록을 생략합니다.
	NoFreelistSync bool        `json:"noFreelistSync"`
	Logger         *log.Logger `json:"-"`
}

// Options는 Config를 기반으로 bbolt 실행 옵션을 구성합니다.
func (cfg *Config) Options() *bolt.Options {
	return &bolt.Options{
		Timeout:         cmp.Or(cfg.Timeout, DefaultTimeout),
		InitialMmapSize: cmp.Or(cfg.InitialMmapSize, DefaultInitialMmapSize),
		FreelistType:    cmp.Or(cfg.FreelistType, DefaultFreelistType),
		NoFreelistSync:  cfg.NoFreelistSync,
	}
}

func (cfg *Config) validate() error {
	if cfg.Timeout < 0 {
		return errors.New("bbolt: timeout must be non-negative")
	}
	if cfg.InitialMmapSize < 0 {
		return errors.New("bbolt: initialMmapSize must be non-negative")
	}
	switch cfg.FreelistType {
	case "", bolt.FreelistArrayType, bolt.FreelistMapType:
		return nil
	default:
		return fmt.Errorf("bbolt: invalid freelistType %q (expected array or hashmap)", cfg.FreelistType)
	}
}

// BoltVFS는 bbolt를 백엔드로 사용하는 VFS 구현체입니다.
type BoltVFS struct {
	db   *bolt.DB
	stop func() bool
}

var _ vfs.VFS = (*BoltVFS)(nil)

func New(cfg *Config) (*BoltVFS, error) {
	return openDB(cfg, false)
}

// OpenExisting은 등록된 DB의 누락된 파일이나 버킷을 생성하지 않는다.
func OpenExisting(cfg *Config) (*BoltVFS, error) {
	return openDB(cfg, true)
}

func openDB(cfg *Config, existing bool) (*BoltVFS, error) {
	if cfg == nil || strings.TrimSpace(cfg.Path) == "" {
		return nil, vfs.ErrInvalidPath
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	opts := cfg.Options()
	if existing {
		opts.OpenFile = func(name string, flag int, mode os.FileMode) (*os.File, error) {
			f, err := os.OpenFile(name, flag&^os.O_CREATE, mode)
			if err != nil {
				return nil, err
			}
			info, err := f.Stat()
			if err != nil || info.Size() == 0 {
				return nil, errors.Join(errors.New("invalid existing bolt file"), err, f.Close())
			}
			return f, nil
		}
	} else if err := os.MkdirAll(filepath.Dir(cfg.Path), dbDirMode); err != nil {
		return nil, err
	}
	db, err := bolt.Open(cfg.Path, defaultFileMode, opts)
	if err != nil {
		return nil, err
	}
	if existing {
		err = db.View(func(tx *bolt.Tx) error {
			for _, key := range [][]byte{metaBucket, indexBucket, dataBucket, pendingBucket} {
				if tx.Bucket(key) == nil {
					return fmt.Errorf("missing bolt bucket %q", key)
				}
			}
			return nil
		})
	} else {
		err = db.Update(initBuckets)
	}
	if err != nil {
		return nil, errors.Join(err, db.Close())
	}
	fs := &BoltVFS{db: db}
	if err := fs.recoverPending(); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	if cfg.Context != nil {
		logger := cfg.Logger
		fs.stop = context.AfterFunc(cfg.Context, func() {
			if err := db.Close(); err != nil && logger != nil {
				logger.Printf("close bbolt VFS: %v", err)
			}
		})
	}
	return fs, nil
}

func initBuckets(tx *bolt.Tx) error {
	for _, name := range [][]byte{metaBucket, indexBucket, dataBucket, pendingBucket} {
		if _, err := tx.CreateBucketIfNotExists(name); err != nil {
			return err
		}
	}
	return nil
}

func (fs *BoltVFS) Close() error {
	if fs.stop != nil {
		fs.stop()
	}
	return fs.db.Close()
}

type entry struct {
	vfs.Meta
	Blob uuid.UUID `json:"blob"`
}

func cleanPath(p string) (string, error) {
	if strings.ContainsAny(p, "\\\x00") {
		return "", vfs.ErrInvalidPath
	}
	return path.Clean("/" + strings.TrimSpace(p)), nil
}

func pathKey(p string) []byte { return []byte(strings.TrimSuffix(p, "/")) }

func lookup(tx *bolt.Tx, key []byte) (entry, error) {
	var e entry
	value := tx.Bucket(metaBucket).Get(key)
	if value == nil {
		return e, vfs.ErrNotFound
	}
	err := json.Unmarshal(value, &e)
	return e, err
}

func lookupID(tx *bolt.Tx, id uuid.UUID) (entry, error) {
	return lookup(tx, tx.Bucket(indexBucket).Get(id[:]))
}

func save(tx *bolt.Tx, e entry) error {
	key := pathKey(e.Path)
	value, err := json.Marshal(e)
	if err != nil {
		return err
	}
	if err := tx.Bucket(metaBucket).Put(key, value); err != nil {
		return err
	}
	return tx.Bucket(indexBucket).Put(e.ID[:], key)
}

func setPath(e *entry, p string) {
	e.Path = p
	e.Name = path.Base(p)
	if e.IsDir {
		e.Path = strings.TrimSuffix(p, "/") + "/"
	} else {
		e.Extension = strings.ToLower(strings.TrimPrefix(path.Ext(p), "."))
	}
}

func checkParent(tx *bolt.Tx, p string) error {
	parent := path.Dir(strings.TrimSuffix(p, "/"))
	if parent == vfs.Root {
		return nil
	}
	e, err := lookup(tx, pathKey(parent))
	if err != nil {
		return err
	}
	if !e.IsDir {
		return vfs.ErrNotDir
	}
	return nil
}

func (fs *BoltVFS) Create(p string, r io.Reader) (vfs.Meta, error) {
	if r == nil {
		return vfs.Meta{}, errors.New("bbolt: nil file reader")
	}
	return fs.create(p, false, r)
}

func (fs *BoltVFS) Mkdir(p string) (vfs.Meta, error) {
	return fs.create(p, true, nil)
}

func (fs *BoltVFS) create(p string, dir bool, r io.Reader) (vfs.Meta, error) {
	p, err := cleanPath(p)
	if err != nil || p == vfs.Root {
		return vfs.Meta{}, vfs.ErrInvalidPath
	}
	e := entry{Meta: vfs.Meta{ID: uuid.NewV4(), IsDir: dir, Modified: time.Now()}}
	setPath(&e, p)
	if dir {
		err = fs.db.Update(func(tx *bolt.Tx) error {
			if err := checkCreate(tx, p); err != nil {
				return err
			}
			return save(tx, e)
		})
	} else {
		if err = fs.db.View(func(tx *bolt.Tx) error { return checkCreate(tx, p) }); err == nil {
			err = fs.store(&e, r, nil)
		}
	}
	return metaResult(e, err)
}

func metaResult(e entry, err error) (vfs.Meta, error) {
	if err != nil {
		return vfs.Meta{}, err
	}
	return e.Meta, nil
}

func (fs *BoltVFS) Stat(id uuid.UUID) (vfs.Meta, error) {
	return fs.stat(func(tx *bolt.Tx) (entry, error) { return lookupID(tx, id) })
}

func (fs *BoltVFS) StatByPath(p string) (vfs.Meta, error) {
	p, err := cleanPath(p)
	if err != nil || p == vfs.Root {
		return vfs.Meta{}, vfs.ErrInvalidPath
	}
	return fs.stat(func(tx *bolt.Tx) (entry, error) { return lookup(tx, pathKey(p)) })
}

func (fs *BoltVFS) stat(find func(*bolt.Tx) (entry, error)) (vfs.Meta, error) {
	var e entry
	err := fs.db.View(func(tx *bolt.Tx) error {
		var err error
		e, err = find(tx)
		return err
	})
	return metaResult(e, err)
}

func (fs *BoltVFS) Write(id uuid.UUID, r io.Reader) (vfs.Meta, error) {
	if r == nil {
		return vfs.Meta{}, errors.New("bbolt: nil file reader")
	}
	var previous entry
	err := fs.db.View(func(tx *bolt.Tx) error {
		var err error
		previous, err = lookupID(tx, id)
		return err
	})
	if err != nil {
		return vfs.Meta{}, err
	}
	if previous.IsDir {
		return vfs.Meta{}, vfs.ErrAlreadyExists
	}
	e := previous
	err = fs.store(&e, r, &previous)
	return metaResult(e, err)
}

func (fs *BoltVFS) WriteComments(id uuid.UUID, comments string) (vfs.Meta, error) {
	return fs.update(id, func(_ *bolt.Tx, e *entry) error {
		e.Comments = comments
		return nil
	})
}

func (fs *BoltVFS) update(id uuid.UUID, change func(*bolt.Tx, *entry) error) (vfs.Meta, error) {
	var e entry
	err := fs.db.Update(func(tx *bolt.Tx) error {
		var err error
		e, err = lookupID(tx, id)
		if err != nil {
			return err
		}
		if err := change(tx, &e); err != nil {
			return err
		}
		return save(tx, e)
	})
	return metaResult(e, err)
}

func scan(tx *bolt.Tx, prefix string, visit func([]byte, []byte) error) error {
	c := tx.Bucket(metaBucket).Cursor()
	p := []byte(prefix)
	for k, value := c.Seek(p); k != nil && bytes.HasPrefix(k, p); k, value = c.Next() {
		if err := visit(k, value); err != nil {
			return err
		}
	}
	return nil
}

func directory(tx *bolt.Tx, p string) (entry, error) {
	if p == vfs.Root {
		return entry{Meta: vfs.Meta{Path: vfs.Root, Name: vfs.Root, IsDir: true}}, nil
	}
	e, err := lookup(tx, pathKey(p))
	if err == nil && !e.IsDir {
		err = vfs.ErrNotDir
	}
	return e, err
}

func (fs *BoltVFS) List(p string) ([]vfs.Meta, error) {
	p, err := cleanPath(p)
	if err != nil {
		return nil, err
	}
	items := make([]vfs.Meta, 0)
	err = fs.db.View(func(tx *bolt.Tx) error {
		dir, err := directory(tx, p)
		if err != nil {
			return err
		}
		c := tx.Bucket(metaBucket).Cursor()
		prefix := []byte(dir.Path)
		var e entry
		for k, value := c.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix); {
			if slash := bytes.IndexByte(k[len(prefix):], '/'); slash >= 0 {
				// 디렉터리 키와 하위 키 사이에 이름이 비슷한 형제 키가 올 수 있다.
				next := bytes.Clone(k[:len(prefix)+slash+1])
				next[len(next)-1]++
				k, value = c.Seek(next)
				continue
			}
			e = entry{}
			if err := json.Unmarshal(value, &e); err != nil {
				return err
			}
			items = append(items, e.Meta)
			k, value = c.Next()
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return items, nil
}

func (fs *BoltVFS) Tree(p string) (*vfs.TreeNode, error) {
	p, err := cleanPath(p)
	if err != nil {
		return nil, err
	}
	var root *vfs.TreeNode
	err = fs.db.View(func(tx *bolt.Tx) error {
		dir, err := directory(tx, p)
		if err != nil {
			return err
		}
		root = &vfs.TreeNode{Meta: dir.Meta}
		nodes := map[string]*vfs.TreeNode{p: root}
		return scan(tx, dir.Path, func(key, value []byte) error {
			var e entry
			if err := json.Unmarshal(value, &e); err != nil {
				return err
			}
			name := string(key)
			parent := nodes[path.Dir(name)]
			if parent == nil {
				return vfs.ErrNotFound
			}
			node := &vfs.TreeNode{Meta: e.Meta}
			parent.Children = append(parent.Children, node)
			if e.IsDir {
				nodes[name] = node
			}
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	return root, nil
}
