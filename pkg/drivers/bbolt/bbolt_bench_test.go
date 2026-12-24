package bbolt

import (
	"bytes"
	"fmt"
	"io"
	"path/filepath"
	"testing"
	"uuid"

	govfs "github.com/shabatoily/govfs"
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
	benchmarkBoltCopy(b, 1, 0)
}

// 최대 RSS 비교 시 각 하위 항목을 별도 프로세스에서 한 번씩 실행한다.
func BenchmarkBoltCopyMapping(b *testing.B) {
	for _, files := range []int{1, 10} {
		for _, mapping := range []int{0, 256 << 20} {
			b.Run(fmt.Sprintf("files%d/map%d", files, mapping>>20), func(b *testing.B) {
				benchmarkBoltCopy(b, files, mapping)
			})
		}
	}
}

func benchmarkBoltCopy(b *testing.B, files, mapping int) {
	db, err := New(&Config{Path: filepath.Join(b.TempDir(), "drive.db"), InitialMmapSize: mapping})
	require.NoError(b, err)
	b.Cleanup(func() { require.NoError(b, db.Close()) })
	const size = 100 << 20
	if files > 1 {
		_, err = db.Mkdir("/source")
		require.NoError(b, err)
	}
	for i := range files {
		name := "/source"
		if files > 1 {
			name = fmt.Sprintf("/source/%d", i)
		}
		_, err = db.Create(name, io.LimitReader(zeroReader{}, int64(size/files)))
		require.NoError(b, err)
	}
	src, err := db.StatByPath("/source")
	require.NoError(b, err)
	b.SetBytes(size)
	b.ResetTimer()
	for range b.N {
		dest, err := db.Copy(src.ID, "/copy")
		b.StopTimer()
		require.NoError(b, err)
		if files == 1 {
			require.Equal(b, int64(size), dest.Size)
		} else {
			items, err := db.List("/copy")
			require.NoError(b, err)
			require.Len(b, items, files)
		}
		require.NoError(b, db.Delete(dest.ID))
		b.StartTimer()
	}
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

// 전체 항목 수를 고정하고 루트의 직계 자식 수만 바꾼다.
func BenchmarkBoltList(b *testing.B) {
	for _, direct := range []int{10, 10_000} {
		b.Run(fmt.Sprint(direct), func(b *testing.B) {
			db := openBenchDB(b)
			tx, err := db.db.Begin(true)
			require.NoError(b, err)
			for i := range 10_000 {
				name := fmt.Sprint(i)
				m := govfs.Meta{ID: uuid.NewV4(), Name: name, Path: "/" + name}
				if i == 0 {
					m.Path = "/0/"
					m.IsDir = true
				} else if i >= direct {
					m.Path = "/0/" + name
				}
				require.NoError(b, save(tx, entry{Meta: m}))
			}
			require.NoError(b, tx.Commit())
			b.ResetTimer()
			for range b.N {
				items, err := db.List("/")
				if err != nil || len(items) != direct {
					b.Fatalf("List: %d entries, %v", len(items), err)
				}
			}
		})
	}
}

// 원본 준비를 제외한 생성과 덮어쓰기 비용을 측정한다.
func BenchmarkBoltLargeWrite(b *testing.B) {
	const size = 100 << 20
	for _, name := range []string{"Create", "Write"} {
		b.Run(name, func(b *testing.B) {
			db := openBenchDB(b)
			var meta govfs.Meta
			var err error
			if name == "Write" {
				meta, err = db.Create("/file", io.LimitReader(zeroReader{}, size))
				require.NoError(b, err)
			}
			b.SetBytes(size)
			b.ResetTimer()
			for range b.N {
				r := io.LimitReader(zeroReader{}, size)
				if name == "Write" {
					meta, err = db.Write(meta.ID, r)
				} else {
					meta, err = db.Create("/file", r)
				}
				b.StopTimer()
				require.NoError(b, err)
				require.Equal(b, int64(size), meta.Size)
				if name == "Create" {
					require.NoError(b, db.Delete(meta.ID))
				}
				b.StartTimer()
			}
		})
	}
}
