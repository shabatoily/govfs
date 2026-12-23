package badger

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"testing"
	"uuid"

	govfs "github.com/shabatoily/govfs"
	"github.com/stretchr/testify/require"
)

func openBenchDB(b *testing.B) (*BadgerVFS, func()) {
	dir, err := os.MkdirTemp("", "vfs-bench-badger-*")
	require.NoError(b, err)

	db, err := New(&Config{
		Path:   dir,
		Logger: logger,
	})
	require.NoError(b, err)

	return db, func() {
		_ = db.Close()
		_ = os.RemoveAll(dir)
	}
}

func Benchmark_BadgerVFS_Create(b *testing.B) {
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
			vfs, cleanup := openBenchDB(b)
			b.Cleanup(cleanup)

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

func Benchmark_BadgerVFS_Read(b *testing.B) {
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
			vfs, cleanup := openBenchDB(b)
			defer cleanup()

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

func Benchmark_BadgerVFS_Seek(b *testing.B) {
	// 50MB 파일로 테스트 (청크 여러 개를 넘나드는 것을 시뮬레이션)
	size := 50 * 1024 * 1024
	data := make([]byte, size)

	vfs, cleanup := openBenchDB(b)
	defer cleanup()

	// 파일 1개 생성
	meta, err := vfs.Create("/bench_seek", bytes.NewReader(data))
	require.NoError(b, err)

	f, err := vfs.Open(meta.ID)
	require.NoError(b, err)
	defer f.Close()

	b.SetBytes(1024) // 1회 Seek마다 읽을 데이터 양 (가정)
	b.ResetTimer()

	for i := range b.N {
		// 임의의 위치로 점프 (0 ~ size-1024)
		// 벤치마크 안정성을 위해 단순한 패턴 사용: (i * 1024) % (size - 1024)
		offset := int64((i * 102400) % (size - 1024))

		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			b.Fatal(err)
		}

		// Seek 후 조금 읽기 (실제 로드 유발)
		buf := make([]byte, 1024)
		if _, err := f.Read(buf); err != nil {
			b.Fatal(err)
		}
	}
}

// 전체 청크를 한 번에 요청하는 복사 경로의 읽기 비용을 측정한다.
func BenchmarkBadgerFullChunk(b *testing.B) {
	db, cleanup := openBenchDB(b)
	b.Cleanup(cleanup)
	data := make([]byte, 4*ChunkSize)
	meta, err := db.Create("/full", bytes.NewReader(data))
	require.NoError(b, err)
	b.SetBytes(int64(len(data)))
	b.ResetTimer()
	for range b.N {
		f, err := db.Open(meta.ID)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := io.ReadFull(f, data); err != nil {
			b.Fatal(err)
		}
		if err := f.Close(); err != nil {
			b.Fatal(err)
		}
	}
}

// 전체 항목 수를 고정하고 루트의 직계 자식 수만 바꾼다.
func BenchmarkBadgerList(b *testing.B) {
	for _, direct := range []int{10, 10_000} {
		b.Run(fmt.Sprint(direct), func(b *testing.B) {
			db, cleanup := openBenchDB(b)
			b.Cleanup(cleanup)
			wb := db.db.NewWriteBatch()
			defer wb.Cancel()
			for i := range 10_000 {
				name := fmt.Sprint(i)
				m := govfs.Meta{ID: uuid.NewV4(), Name: name, Path: "/" + name}
				if i == 0 {
					m.Path = "/0/"
					m.IsDir = true
				} else if i >= direct {
					m.Path = "/0/" + name
				}
				v, err := json.Marshal(internalMeta{Meta: m})
				require.NoError(b, err)
				require.NoError(b, wb.Set(makeKey(prefixMeta, []byte(m.Path)), v))
			}
			require.NoError(b, wb.Flush())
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
