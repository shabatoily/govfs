package bbolt

import (
	"bytes"
	"fmt"
	"io"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func openBenchDB(b *testing.B) *BoltVFS {
	db, err := New(&Config{Path: filepath.Join(b.TempDir(), "drive.db")})
	require.NoError(b, err)
	b.Cleanup(func() { require.NoError(b, db.Close()) })
	return db
}

func Benchmark_BoltVFS_Create(b *testing.B) {
	benchmarks := []struct {
		name string
		size int
	}{
		{name: "1KB", size: 1024},
		{name: "4KB", size: 4096},
		{name: "1MB", size: 1024 * 1024},
	}

	for _, bm := range benchmarks {
		b.Run(bm.name, func(b *testing.B) {
			vfs := openBenchDB(b)

			data := make([]byte, bm.size)
			b.SetBytes(int64(bm.size))

			_, err := vfs.Mkdir("/bench/")
			require.NoError(b, err)

			paths := make([]string, b.N)
			for i := range b.N {
				paths[i] = fmt.Sprintf("/bench/%d", i)
			}
			b.ResetTimer()

			for i := range b.N {
				_, err := vfs.Create(paths[i], bytes.NewReader(data))
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func Benchmark_BoltVFS_Read(b *testing.B) {
	benchmarks := []struct {
		name string
		size int
	}{
		{name: "1KB", size: 1024},
		{name: "4KB", size: 4096},
		{name: "1MB", size: 1024 * 1024},
	}

	for _, bm := range benchmarks {
		b.Run(bm.name, func(b *testing.B) {
			vfs := openBenchDB(b)

			data := make([]byte, bm.size)
			meta, err := vfs.Create("/bench_read", bytes.NewReader(data))
			require.NoError(b, err)

			b.SetBytes(int64(bm.size))
			b.ResetTimer()

			for range b.N {
				f, err := vfs.Open(meta.ID)
				if err != nil {
					b.Fatal(err)
				}
				_, err = io.Copy(io.Discard, f)
				if err != nil {
					b.Fatal(err)
				}
				_ = f.Close()
			}
		})
	}
}

func Benchmark_BoltVFS_Seek(b *testing.B) {
	size := 50 * 1024 * 1024
	data := make([]byte, size)

	vfs := openBenchDB(b)

	meta, err := vfs.Create("/bench_seek", bytes.NewReader(data))
	require.NoError(b, err)

	f, err := vfs.Open(meta.ID)
	require.NoError(b, err)
	defer f.Close()

	b.SetBytes(1024)
	b.ResetTimer()

	for i := range b.N {
		offset := int64((i * 102400) % (size - 1024))

		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			b.Fatal(err)
		}

		buf := make([]byte, 1024)
		if _, err := f.Read(buf); err != nil {
			b.Fatal(err)
		}
	}
}

// 원본 생성과 복사본 삭제를 제외하고 대용량 파일 복사 비용을 측정한다.
func BenchmarkBoltCopy100MB(b *testing.B) {
	db := openBenchDB(b)
	const size = 100 << 20
	src, err := db.Create("/source", io.LimitReader(zeroReader{}, size))
	require.NoError(b, err)
	b.SetBytes(size)
	b.ResetTimer()
	for range b.N {
		dest, err := db.Copy(src.ID, "/copy")
		b.StopTimer()
		require.NoError(b, err)
		require.Equal(b, int64(size), dest.Size)
		require.NoError(b, db.Delete(dest.ID))
		b.StartTimer()
	}
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}
