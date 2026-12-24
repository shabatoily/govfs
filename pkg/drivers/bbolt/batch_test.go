package bbolt

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
	"uuid"

	vfs "github.com/shabatoily/govfs"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

func openBatchDB(t *testing.T, path string) *BoltVFS {
	t.Helper()
	fs, err := New(&Config{Path: path})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, fs.Close()) })
	return fs
}

func assertBlobs(t *testing.T, db *BoltVFS, pending, total int) {
	t.Helper()
	require.NoError(t, db.db.View(func(tx *bolt.Tx) error {
		require.Equal(t, pending, tx.Bucket(pendingBucket).Stats().KeyN)
		n := 0
		err := tx.Bucket(dataBucket).ForEachBucket(func(_ []byte) error { n++; return nil })
		require.Equal(t, total, n)
		return err
	}))
}

func assertContent(t *testing.T, db *BoltVFS, meta vfs.Meta, want string) {
	t.Helper()
	f, err := db.Open(meta.ID)
	require.NoError(t, err)
	defer f.Close()
	got, err := io.ReadAll(f)
	require.NoError(t, err)
	require.Len(t, got, len(want))
	require.Equal(t, want, string(got))
}

// 첫 배치가 커밋된 뒤에만 호출된다. 트랜잭션 안에서 입력을 기다리면 이 테스트가 막힌다.
type afterBatch func()

func (fn afterBatch) Read([]byte) (int, error) { fn(); return 0, io.EOF }
func pauseAfterBatch(fn func()) io.Reader {
	return io.MultiReader(io.LimitReader(zeroReader{}, batchBytes+1), afterBatch(fn))
}

func committedID(t *testing.T, db *BoltVFS) int {
	t.Helper()
	var id int
	require.NoError(t, db.db.View(func(tx *bolt.Tx) error { id = tx.ID(); return nil }))
	return id
}

func TestBatchBoundaries(t *testing.T) {
	db := openBatchDB(t, filepath.Join(t.TempDir(), "data.db"))
	content := strings.Repeat("abcdefg", 2*batchBytes/7+2)
	for _, n := range []int{batchBytes - 1, batchBytes, batchBytes + 1, 2 * batchBytes, 2*batchBytes + 1} {
		before := committedID(t, db)
		meta, err := db.Create("/file", strings.NewReader(content[:n]))
		require.NoError(t, err)
		require.Equal(t, (n+batchBytes-1)/batchBytes, committedID(t, db)-before)
		require.Equal(t, int64(n), meta.Size)
		assertContent(t, db, meta, content[:n])
		assertBlobs(t, db, 0, 1)
		require.NoError(t, db.Delete(meta.ID))
		assertBlobs(t, db, 0, 0)
	}
}

func TestBatchDirectoryCopyBoundary(t *testing.T) {
	db := openBatchDB(t, filepath.Join(t.TempDir(), "data.db"))
	dir, err := db.Mkdir("/dir")
	require.NoError(t, err)
	for _, name := range []string{"/dir/a", "/dir/b"} {
		_, err := db.Create(name, io.LimitReader(zeroReader{}, batchBytes/2))
		require.NoError(t, err)
	}
	before := committedID(t, db)
	_, err = db.Copy(dir.ID, "/copy")
	require.NoError(t, err)
	require.Equal(t, before+1, committedID(t, db))
	assertBlobs(t, db, 0, 4)
}

func TestBatchVisibilityAndConflicts(t *testing.T) {
	db := openBatchDB(t, filepath.Join(t.TempDir(), "data.db"))
	old, err := db.Create("/file", strings.NewReader("old"))
	require.NoError(t, err)
	var snapshot bytes.Buffer
	_, err = db.Write(old.ID, pauseAfterBatch(func() {
		assertBlobs(t, db, 1, 2)
		assertContent(t, db, old, "old")
		_, err := db.Backup(&snapshot, 0)
		require.NoError(t, err)
		_, err = db.Write(old.ID, strings.NewReader("winner"))
		require.NoError(t, err)
	}))
	require.ErrorIs(t, err, errChanged)
	assertContent(t, db, old, "winner")
	assertBlobs(t, db, 0, 1)
	_, err = db.Create("/new", pauseAfterBatch(func() {
		_, err := db.StatByPath("/new")
		require.ErrorIs(t, err, vfs.ErrNotFound)
		_, err = db.Create("/new", strings.NewReader("first"))
		require.NoError(t, err)
	}))
	require.ErrorIs(t, err, vfs.ErrAlreadyExists)
	assertBlobs(t, db, 0, 2)
	_, err = db.Create("/stale", pauseAfterBatch(func() {
		require.NoError(t, db.Load(&snapshot, 0))
	}))
	require.ErrorIs(t, err, errChanged)
	assertContent(t, db, old, "old")
	assertBlobs(t, db, 0, 1)
}

func TestBatchFailureAndCopy(t *testing.T) {
	db := openBatchDB(t, filepath.Join(t.TempDir(), "data.db"))
	dir, err := db.Mkdir("/dir")
	require.NoError(t, err)
	old, err := db.Create("/dir/file", strings.NewReader("original"))
	require.NoError(t, err)
	broken := io.MultiReader(io.LimitReader(zeroReader{}, 2*batchBytes+1), iotest.ErrReader(io.ErrUnexpectedEOF))
	_, err = db.Write(old.ID, broken)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	assertContent(t, db, old, "original")
	assertBlobs(t, db, 0, 1)
	want := strings.Repeat("abcdefg", batchBytes/7+1)
	large, err := db.Write(old.ID, strings.NewReader(want))
	require.NoError(t, err)
	require.Equal(t, old.ID, large.ID)
	_, err = db.Copy(dir.ID, "/copy")
	require.NoError(t, err)
	child, err := db.StatByPath("/copy/file")
	require.NoError(t, err)
	require.NoError(t, db.Delete(dir.ID))
	assertContent(t, db, child, want)
	assertBlobs(t, db, 0, 1)
	before := committedID(t, db)
	_, err = db.Write(child.ID, strings.NewReader("small"))
	require.NoError(t, err)
	require.Equal(t, before+1, committedID(t, db))
	assertContent(t, db, child, "small")
	assertBlobs(t, db, 0, 1)
}

func TestBatchProcessExit(t *testing.T) {
	const env = "GOVFS_BOLT_BATCH_TEST_PATH"
	if path := os.Getenv(env); path != "" {
		db := openBatchDB(t, path)
		old, err := db.Create("/file", strings.NewReader("old"))
		require.NoError(t, err)
		_, err = db.Write(old.ID, pauseAfterBatch(func() {
			assertBlobs(t, db, 1, 2)
			os.Exit(27)
		}))
		t.Fatalf("failed to interrupt write: %v", err)
	}
	path := filepath.Join(t.TempDir(), "data.db")
	exe, err := os.Executable()
	require.NoError(t, err)
	child := exec.CommandContext(t.Context(), exe, "-test.run=^TestBatchProcessExit$")
	child.Env = append(os.Environ(), env+"="+path)
	out, err := child.CombinedOutput()
	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit, "%s", out)
	require.Equal(t, 27, exit.ExitCode(), "%s", out)
	db := openBatchDB(t, path)
	meta, err := db.StatByPath("/file")
	require.NoError(t, err)
	assertContent(t, db, meta, "old")
	assertBlobs(t, db, 0, 1)
}

// 최종 커밋과 이전 Blob 정리 사이에 종료한 상태에서 다시 연다.
func TestBatchRecoveryAfterCommit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.db")
	db, err := New(&Config{Path: path})
	require.NoError(t, err)
	meta, err := db.Create("/file", io.LimitReader(zeroReader{}, inlineDeleteLimit+1))
	require.NoError(t, err)
	var obsolete []uuid.UUID
	require.NoError(t, db.db.Update(func(tx *bolt.Tx) error {
		old, err := lookupID(tx, meta.ID)
		if err != nil {
			return err
		}
		next := old
		next.Blob = uuid.NewV4()
		next.Size = 0
		if err := appendBatch(tx, &next, [][]byte{[]byte("new")}, true); err != nil {
			return err
		}
		return finishWrite(tx, &next, &old, &obsolete)
	}))
	assertBlobs(t, db, 1, 2)
	require.NoError(t, db.Close())
	reopened := openBatchDB(t, path)
	assertBlobs(t, reopened, 0, 1)
	assertContent(t, reopened, meta, "new")
}

// 두 번째 파일의 데이터가 잘못된 경우 앞선 배치까지 정리하고 기존 대상을 보존한다.
func TestBatchCopyRollback(t *testing.T) {
	db := openBatchDB(t, filepath.Join(t.TempDir(), "dir.db"))
	dir, err := db.Mkdir("/dir")
	require.NoError(t, err)
	_, err = db.Create("/dir/a", io.LimitReader(zeroReader{}, batchBytes))
	require.NoError(t, err)
	broken, err := db.Create("/dir/b", strings.NewReader("source"))
	require.NoError(t, err)
	target, err := db.Create("/target", strings.NewReader("target"))
	require.NoError(t, err)
	require.NoError(t, db.db.Update(func(tx *bolt.Tx) error {
		e, err := lookupID(tx, broken.ID)
		if err != nil {
			return err
		}
		return tx.Bucket(dataBucket).Bucket(e.Blob[:]).Delete(chunkKey(0))
	}))
	_, err = db.Copy(dir.ID, target.Path, target.ID)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	assertContent(t, db, target, "target")
	assertBlobs(t, db, 0, 3)
	_, err = db.StatByPath("/target/a")
	require.ErrorIs(t, err, vfs.ErrNotFound)
}

func TestBatchInlineDelete(t *testing.T) {
	db := openBatchDB(t, filepath.Join(t.TempDir(), "data.db"))
	old, err := db.Create("/file", io.LimitReader(zeroReader{}, inlineDeleteLimit))
	require.NoError(t, err)
	before := committedID(t, db)
	_, err = db.Write(old.ID, strings.NewReader("new"))
	require.NoError(t, err)
	require.Equal(t, before+1, committedID(t, db))
	assertContent(t, db, old, "new")
	assertBlobs(t, db, 0, 1)
}

func TestBatchShortReads(t *testing.T) {
	db := openBatchDB(t, filepath.Join(t.TempDir(), "data.db"))
	want := strings.Repeat("ab", chunkSize+1)
	meta, err := db.Create("/file", iotest.DataErrReader(iotest.HalfReader(strings.NewReader(want))))
	require.NoError(t, err)
	assertContent(t, db, meta, want)
	broken := io.MultiReader(io.LimitReader(zeroReader{}, 2*chunkSize), iotest.ErrReader(io.ErrUnexpectedEOF))
	_, err = db.Write(meta.ID, iotest.DataErrReader(broken))
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	assertContent(t, db, meta, want)
}
