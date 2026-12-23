package bbolt

import (
	"bytes"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"

	vfs "github.com/shabatoily/govfs"
	"github.com/stretchr/testify/require"
	berrors "go.etcd.io/bbolt/errors"
)

func TestPersistenceAndRestore(t *testing.T) {
	cfg := &Config{Path: filepath.Join(t.TempDir(), "drive.db")}
	fs, err := New(cfg)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, fs.Close()) })

	dir, err := fs.Mkdir("docs")
	require.NoError(t, err)
	want := strings.Repeat("a", chunkSize) + "bc"
	meta, err := fs.Create("/docs/file.TXT", strings.NewReader(want))
	require.NoError(t, err)
	require.Equal(t, "txt", meta.Extension)
	_, err = fs.Create("/docs", strings.NewReader(""))
	require.ErrorIs(t, err, vfs.ErrAlreadyExists)
	items, err := fs.List(vfs.Root)
	require.NoError(t, err)
	require.Len(t, items, 1)
	require.Equal(t, dir.ID, items[0].ID)
	tree, err := fs.Tree("docs")
	require.NoError(t, err)
	require.Len(t, tree.Children, 1)
	require.Equal(t, meta.ID, tree.Children[0].Meta.ID)

	// 청크 일부를 기록한 뒤 실패해도 기존 파일은 유지됩니다.
	broken := io.MultiReader(strings.NewReader(want), iotest.ErrReader(io.ErrUnexpectedEOF))
	_, err = fs.Write(meta.ID, broken)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)

	require.NoError(t, fs.Close())
	fs, err = New(cfg)
	require.NoError(t, err)
	f, err := fs.Open(meta.ID)
	require.NoError(t, err)
	_, err = f.Seek(chunkSize-1, io.SeekStart)
	require.NoError(t, err)
	data, err := io.ReadAll(f)
	require.NoError(t, err)
	require.Equal(t, "abc", string(data))
	require.NoError(t, f.Close())

	var backup bytes.Buffer
	n, err := fs.Backup(&backup, 0)
	require.NoError(t, err)
	require.Equal(t, uint64(backup.Len()), n)
	updated, err := fs.Write(meta.ID, strings.NewReader(""))
	require.NoError(t, err)
	require.Zero(t, updated.Size)
	bad := backup.Bytes()[:backup.Len()-1]
	require.Error(t, fs.Load(bytes.NewReader(bad), 0))
	current, err := fs.Stat(meta.ID)
	require.NoError(t, err)
	require.Zero(t, current.Size)

	require.NoError(t, fs.Load(&backup, 0))
	restored, err := fs.StatByPath(meta.Path)
	require.NoError(t, err)
	require.Equal(t, meta.ID, restored.ID)
	require.Equal(t, meta.Size, restored.Size)
	require.NoError(t, fs.Delete(dir.ID))
	_, err = fs.Stat(meta.ID)
	require.ErrorIs(t, err, vfs.ErrNotFound)
}

func TestCopyChunksAcrossGrowth(t *testing.T) {
	cfg := &Config{Path: filepath.Join(t.TempDir(), "copy.db")}
	db, err := New(cfg)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	dir, err := db.Mkdir("/original")
	require.NoError(t, err)
	want := strings.Repeat("abcdefg", chunkSize+1)
	_, err = db.Create("/original/file", strings.NewReader(want))
	require.NoError(t, err)
	_, err = db.Copy(dir.ID, "/copied")
	require.NoError(t, err)
	require.NoError(t, db.Delete(dir.ID))
	require.NoError(t, db.Close())
	db, err = New(cfg)
	require.NoError(t, err)
	meta, err := db.StatByPath("/copied/file")
	require.NoError(t, err)
	f, err := db.Open(meta.ID)
	require.NoError(t, err)
	defer f.Close()
	got, err := io.ReadAll(f)
	require.NoError(t, err)
	require.Equal(t, want, string(got))
}

func TestDefaultOptions(t *testing.T) {
	opts := (&Config{}).Options()
	require.Equal(t, DefaultTimeout, opts.Timeout)
	require.Equal(t, DefaultInitialMmapSize, opts.InitialMmapSize)
	require.Equal(t, DefaultFreelistType, opts.FreelistType)
	require.False(t, opts.NoFreelistSync)
}

func TestBlobBoundaries(t *testing.T) {
	fs, err := New(&Config{Path: filepath.Join(t.TempDir(), "drive.db")})
	require.NoError(t, err)
	defer func() { require.NoError(t, fs.Close()) }()

	data := bytes.Repeat([]byte("abcdefg"), chunkSize)
	for _, size := range []int{0, chunkSize - 1, chunkSize, chunkSize + 1, 2 * chunkSize} {
		want := data[:size]
		meta, err := fs.Create("/data", bytes.NewReader(want))
		require.NoError(t, err)
		require.Equal(t, int64(size), meta.Size)
		f, err := fs.Open(meta.ID)
		require.NoError(t, err)
		got, err := io.ReadAll(f)
		require.NoError(t, err)
		require.Equal(t, want, got)
		require.NoError(t, f.Close())
		require.NoError(t, fs.Delete(meta.ID))
	}
}

func TestBufferedSeekAndGrowth(t *testing.T) {
	fs, err := New(&Config{Path: filepath.Join(t.TempDir(), "drive.db")})
	require.NoError(t, err)
	defer func() { require.NoError(t, fs.Close()) }()
	data := bytes.Repeat([]byte("abcdefg"), chunkSize)
	meta, err := fs.Create("/data", bytes.NewReader(data[:chunkSize+1]))
	require.NoError(t, err)
	f, err := fs.Open(meta.ID)
	require.NoError(t, err)
	defer func() { require.NoError(t, f.Close()) }()

	// 작은 연속 읽기는 트랜잭션을 줄이고, 전송이 멈춘 동안에도 DB 확장을 허용한다.
	before := fs.db.Stats().TxN
	buf := make([]byte, 4096)
	for i := range 4 {
		_, err = io.ReadFull(f, buf)
		require.NoError(t, err)
		require.Equal(t, data[i*len(buf):(i+1)*len(buf)], buf)
	}
	require.Less(t, fs.db.Stats().TxN-before, 4)
	require.Zero(t, fs.db.Stats().OpenTxN)
	_, err = fs.Create("/larger", bytes.NewReader(data))
	require.NoError(t, err)

	_, err = f.Seek(-chunkSize, io.SeekCurrent)
	require.Error(t, err)
	pos, err := f.Seek(-1, io.SeekCurrent)
	require.NoError(t, err)
	require.Equal(t, int64(4*len(buf)-1), pos)
	_, err = io.ReadFull(f, buf)
	require.NoError(t, err)
	require.Equal(t, data[pos:pos+int64(len(buf))], buf)
	_, err = io.ReadFull(f, buf)
	require.NoError(t, err)
	_, err = f.Seek(-2, io.SeekEnd)
	require.NoError(t, err)
	tail, err := io.ReadAll(f)
	require.NoError(t, err)
	require.Equal(t, data[chunkSize-1:chunkSize+1], tail)
}

// 복사 중 DB 확장에 실패해도 교체 대상과 원본이 모두 남아야 한다.
func TestCopyGrowthFailureRollsBack(t *testing.T) {
	cfg := &Config{Path: filepath.Join(t.TempDir(), "limited.db")}
	db, err := New(cfg)
	require.NoError(t, err)
	want := strings.Repeat("data", chunkSize)
	src, err := db.Create("/source", strings.NewReader(want))
	require.NoError(t, err)
	dst, err := db.Create("/target", strings.NewReader("old"))
	require.NoError(t, err)
	db.db.MaxSize = chunkSize
	_, err = db.Copy(src.ID, dst.Path, dst.ID)
	require.ErrorIs(t, err, berrors.ErrMaxSizeReached)
	require.NoError(t, db.Close())
	db, err = New(cfg)
	require.NoError(t, err)
	defer db.Close()
	for _, item := range []struct {
		meta    vfs.Meta
		content string
	}{{src, want}, {dst, "old"}} {
		current, err := db.StatByPath(item.meta.Path)
		require.NoError(t, err)
		require.Equal(t, item.meta.ID, current.ID)
		f, err := db.Open(current.ID)
		require.NoError(t, err)
		got, err := io.ReadAll(f)
		require.NoError(t, err)
		require.NoError(t, f.Close())
		require.Equal(t, item.content, string(got))
	}
}
