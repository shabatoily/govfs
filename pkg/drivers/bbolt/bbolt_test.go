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
