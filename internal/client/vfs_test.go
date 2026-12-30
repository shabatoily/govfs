package client_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/goccy/go-json"
	vfs "github.com/shabatoily/govfs"
	"github.com/shabatoily/govfs/internal/client"
	"github.com/shabatoily/govfs/internal/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newRandomMetaRes(isDir bool) types.MetaRes {
	id := uuid.NewV4()
	randPath := uuid.NewV4()
	return types.MetaRes{
		Meta: vfs.Meta{
			ID:       id,
			Name:     id.String(),
			Path:     "/" + randPath.String(),
			Size:     0,
			IsDir:    isDir,
			Modified: time.Now(),
		},
		URL: "/vfs/" + id.String(),
	}
}

func TestVFSClient_List(t *testing.T) {
	meta := newRandomMetaRes(true)
	expectedRes := types.VfsRes[[]types.MetaRes]{
		ViewType: types.ViewTypeList,
		Path:     "/",
		Payload: []types.MetaRes{
			meta,
		},
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/vfs", r.URL.Path)
		assert.Equal(t, "/", r.URL.Query().Get("q"))
		encErr := json.NewEncoder(w).Encode(expectedRes)
		assert.NoError(t, encErr)
	}))
	defer server.Close()

	c := client.New(server.URL)
	res, err := c.VFS().List(context.Background(), "/")
	require.NoError(t, err)
	require.NotEmpty(t, res)
}

func TestVFSClient_Search(t *testing.T) {
	expected := []types.MetaRes{newRandomMetaRes(false)}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/vfs/search", r.URL.Path)
		assert.Equal(t, "annual report", r.URL.Query().Get("q"))
		assert.NoError(t, json.NewEncoder(w).Encode(expected))
	}))
	defer server.Close()

	res, err := client.New(server.URL).VFS().Search(context.Background(), "annual report")
	require.NoError(t, err)
	require.Len(t, res, 1)
	assert.Equal(t, expected[0].ID, res[0].ID)
}

func TestVFSClient_Read(t *testing.T) {
	id := uuid.NewV4()
	content := "hello world"
	expectedMeta := types.MetaRes{
		// Fill minimal fields
		Meta: vfs.Meta{
			ID:       id,
			Path:     "/test.txt",
			Name:     "test.txt",
			Size:     0,
			IsDir:    false,
			Modified: time.Now(),
		},
		URL: "/vfs/" + id.String(),
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/stat") {
			err := json.NewEncoder(w).Encode(expectedMeta)
			assert.NoError(t, err)
			return
		}
		assert.Equal(t, "/vfs/"+id.String(), r.URL.Path)
		_, err := w.Write([]byte(content))
		assert.NoError(t, err)
	}))
	defer server.Close()

	c := client.New(server.URL)
	rc, meta, err := c.VFS().Read(context.Background(), id)
	require.NoError(t, err)
	defer rc.Close()
	assert.Equal(t, expectedMeta.Name, meta.Name) // Check a field

	buf := new(bytes.Buffer)
	_, err = io.Copy(buf, rc)
	require.NoError(t, err)
	assert.Equal(t, content, buf.String())
}

func TestVFSClient_CreateDir(t *testing.T) {
	dirName := "new-dir"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/vfs", r.URL.Path)
		assert.Equal(t, http.MethodPost, r.Method)

		r.Body = http.MaxBytesReader(w, r.Body, 32<<20)
		err := r.ParseMultipartForm(30 << 20)
		assert.NoError(t, err)
		assert.Equal(t, "true", r.FormValue("isDir"))
		assert.Equal(t, dirName, r.FormValue("name"))

		w.WriteHeader(http.StatusAccepted)
	}))
	defer server.Close()

	c := client.New(server.URL)
	err := c.VFS().CreateDir(context.Background(), dirName)
	assert.NoError(t, err)
}

func TestVFSClient_CreateFile(t *testing.T) {
	fileName := "new-file.txt"
	fileContent := "file content"

	tempDir := t.TempDir()
	filePath := filepath.Join(tempDir, fileName)
	err := os.WriteFile(filePath, []byte(fileContent), 0o600)
	require.NoError(t, err)
	defer os.Remove(filePath)

	file, err := os.Open(filePath)
	require.NoError(t, err)
	defer file.Close()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/vfs", r.URL.Path)
		assert.Equal(t, http.MethodPost, r.Method)

		r.Body = http.MaxBytesReader(w, r.Body, 32<<20)
		parseErr := r.ParseMultipartForm(32 << 20)
		assert.NoError(t, parseErr)
		assert.Equal(t, "false", r.FormValue("isDir"))
		assert.Equal(t, fileName, r.FormValue("name"))

		file, header, fileErr := r.FormFile("file")
		assert.NoError(t, fileErr)
		assert.Equal(t, fileName, header.Filename)

		buf := new(bytes.Buffer)
		_, copyErr := io.Copy(buf, file)
		assert.NoError(t, copyErr)
		assert.Equal(t, fileContent, buf.String())

		w.WriteHeader(http.StatusAccepted)
	}))
	defer server.Close()

	c := client.New(server.URL)
	err = c.VFS().CreateFile(context.Background(), fileName, file)
	require.NoError(t, err)
	_, err = file.Seek(0, io.SeekStart)
	require.NoError(t, err)
}

func TestVFSClient_FileOps_Write(t *testing.T) {
	id := uuid.NewV4()
	content := "updated content"
	expectedMeta := types.MetaRes{}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/vfs/"+id.String(), r.URL.Path)
		assert.Equal(t, http.MethodPut, r.Method)

		var req types.WriteReq
		decErr := json.NewDecoder(r.Body).Decode(&req)
		assert.NoError(t, decErr)
		assert.Equal(t, content, req.Content)

		w.WriteHeader(http.StatusAccepted)
		encErr := json.NewEncoder(w).Encode(expectedMeta)
		assert.NoError(t, encErr)
	}))
	defer server.Close()

	c := client.New(server.URL)
	err := c.VFS().Write(context.Background(), id, content)
	assert.NoError(t, err)
}

func TestVFSClient_FileOps_Move(t *testing.T) {
	id := uuid.NewV4()
	dst := "moved-loc"
	expectedMeta := types.MetaRes{}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/vfs/"+id.String(), r.URL.Path)
		assert.Equal(t, http.MethodPatch, r.Method)

		var req types.DstReq
		err := json.NewDecoder(r.Body).Decode(&req)
		assert.NoError(t, err)
		assert.Equal(t, dst, req.Name)

		w.WriteHeader(http.StatusAccepted)
		encErr := json.NewEncoder(w).Encode(expectedMeta)
		assert.NoError(t, encErr)
	}))
	defer server.Close()

	c := client.New(server.URL)
	err := c.VFS().Move(context.Background(), id, dst)
	assert.NoError(t, err)
}

func TestVFSClient_FileOps_Copy(t *testing.T) {
	id := uuid.NewV4()
	dst := "copy-loc"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/vfs/"+id.String()+"/copy", r.URL.Path)
		assert.Equal(t, http.MethodPost, r.Method)

		var req types.DstReq
		err := json.NewDecoder(r.Body).Decode(&req)
		assert.NoError(t, err)
		assert.Equal(t, dst, req.Name)

		w.WriteHeader(http.StatusAccepted)
	}))
	defer server.Close()

	c := client.New(server.URL)
	err := c.VFS().Copy(context.Background(), id, dst)
	assert.NoError(t, err)
}

func TestVFSClient_Transfer(t *testing.T) {
	sourceID, destinationID, fileID := uuid.NewV4(), uuid.NewV4(), uuid.NewV4()
	want := types.DriveTransferRes{Destination: types.MetaRes{Meta: vfs.Meta{ID: uuid.NewV4(), Path: "/copied", Name: "copied"}, URL: "/vfs/copied"}, SourceRemoved: true}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/vfs/"+fileID.String()+"/transfer", r.URL.Path)
		assert.Equal(t, sourceID.String(), r.Header.Get("X-Drive-ID"))
		var req types.DriveTransferReq
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		assert.Equal(t, destinationID, req.DestinationDriveID)
		assert.Equal(t, "/copied", req.DestinationPath)
		assert.Equal(t, "move", req.Operation)
		w.WriteHeader(http.StatusCreated)
		assert.NoError(t, json.NewEncoder(w).Encode(want))
	}))
	defer server.Close()

	c := client.New(server.URL)
	c.SetDriveID(sourceID)
	got, err := c.VFS().Transfer(context.Background(), fileID, types.DriveTransferReq{
		DestinationDriveID: destinationID,
		DestinationPath:    "/copied",
		Operation:          "move",
	})
	require.NoError(t, err)
	assert.Equal(t, want, got)
}

func TestVFSClient_FileOps_Delete(t *testing.T) {
	id := uuid.NewV4()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/vfs/"+id.String(), r.URL.Path)
		assert.Equal(t, http.MethodDelete, r.Method)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer server.Close()

	c := client.New(server.URL)
	err := c.VFS().Delete(context.Background(), id)
	assert.NoError(t, err)
}

func TestVFSClient_Admin_Restore(t *testing.T) {
	fileContent := "backup content"
	fileName := "backup.tar.gz"

	// Create a dummy backup file
	tempDir := t.TempDir()
	filePath := filepath.Join(tempDir, fileName)
	err := os.WriteFile(filePath, []byte(fileContent), 0o600)
	require.NoError(t, err)

	file, err := os.Open(filePath)
	require.NoError(t, err)
	defer file.Close()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/vfs/restore", r.URL.Path)
		assert.Equal(t, http.MethodPost, r.Method)

		r.Body = http.MaxBytesReader(w, r.Body, 32<<20)
		parseErr := r.ParseMultipartForm(30 << 20)
		assert.NoError(t, parseErr)

		file, header, fileErr := r.FormFile("file")
		assert.NoError(t, fileErr)
		assert.Equal(t, "backup", header.Filename)

		buf := new(bytes.Buffer)
		_, copyErr := io.Copy(buf, file)
		assert.NoError(t, copyErr)
		assert.Equal(t, fileContent, buf.String())

		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	c := client.New(server.URL)
	err = c.VFS().Restore(context.Background(), file)
	assert.NoError(t, err)
}

func TestVFSClient_Admin_Backup(t *testing.T) {
	content := "backup content"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/vfs/backup", r.URL.Path)
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "application/json", r.Header.Get("Content-Type"))

		w.WriteHeader(http.StatusOK)
		_, err := w.Write([]byte(content))
		assert.NoError(t, err)
	}))
	defer server.Close()

	c := client.New(server.URL)
	reader, err := c.VFS().Backup(context.Background())
	require.NoError(t, err)
	defer reader.Close()

	buf := new(bytes.Buffer)
	_, err = io.Copy(buf, reader)
	require.NoError(t, err)
	assert.Equal(t, content, buf.String())
}

func TestVFSClient_Admin_Rotate(t *testing.T) {
	newKey := "new-encryption-key"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/badger/rotate", r.URL.Path)
		assert.Equal(t, http.MethodPost, r.Method)

		var req map[string]string
		err := json.NewDecoder(r.Body).Decode(&req)
		assert.NoError(t, err)
		assert.Equal(t, newKey, req["key"])

		w.WriteHeader(http.StatusAccepted)
	}))
	defer server.Close()

	c := client.New(server.URL)
	err := c.VFS().Rotate(context.Background(), newKey)
	assert.NoError(t, err)
}

func TestVFSClient_RotateRequiresBadger(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotImplemented)
	}))
	defer server.Close()

	c := client.New(server.URL)
	err := c.VFS().Rotate(context.Background(), "test-key")
	require.ErrorContains(t, err, "only supported for Badger drives")
}

func TestVFSClient_Meta_Stat(t *testing.T) {
	id := uuid.NewV4()
	expectedMeta := types.MetaRes{
		Meta: vfs.Meta{
			ID:   id,
			Name: "test.txt",
		},
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/vfs/"+id.String()+"/stat", r.URL.Path)
		assert.Equal(t, http.MethodGet, r.Method)

		err := json.NewEncoder(w).Encode(expectedMeta)
		assert.NoError(t, err)
	}))
	defer server.Close()

	c := client.New(server.URL)
	meta, err := c.VFS().Stat(context.Background(), id)
	require.NoError(t, err)
	assert.Equal(t, expectedMeta.Name, meta.Name)
}

func TestVFSClient_Meta_Tree(t *testing.T) {
	expectedRes := types.VfsRes[*types.TreeNodeRes]{
		Payload: &types.TreeNodeRes{
			Meta: types.MetaRes{
				Meta: vfs.Meta{
					Name: "root",
				},
			},
		},
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/vfs", r.URL.Path)
		assert.Equal(t, "/", r.URL.Query().Get("q"))
		assert.Equal(t, "tree", r.URL.Query().Get("viewType"))
		assert.Equal(t, http.MethodGet, r.Method)

		err := json.NewEncoder(w).Encode(expectedRes)
		assert.NoError(t, err)
	}))
	defer server.Close()

	c := client.New(server.URL)
	res, err := c.VFS().Tree(context.Background(), "/")
	require.NoError(t, err)
	assert.Equal(t, "root", res.Meta.Name)
}

func TestVFSClient_Tree_Canceled(t *testing.T) {
	var called atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		called.Store(true)
	}))
	defer server.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	c := client.New(server.URL)
	_, err := c.VFS().Tree(ctx, "/")
	require.Error(t, err)
	assert.False(t, called.Load())
}

func TestVFSClient_Misc_WriteComments(t *testing.T) {
	id := uuid.NewV4()
	comment := "this is a comment"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/vfs/"+id.String()+"/comments", r.URL.Path)
		assert.Equal(t, http.MethodPatch, r.Method)

		var req types.WriteCommentReq
		err := json.NewDecoder(r.Body).Decode(&req)
		assert.NoError(t, err)
		assert.Equal(t, comment, req.Comment)

		w.WriteHeader(http.StatusAccepted)
	}))
	defer server.Close()

	c := client.New(server.URL)
	err := c.VFS().WriteComments(context.Background(), id, comment)
	assert.NoError(t, err)
}

func TestWriteAcceptsEmptyResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))
	defer server.Close()
	require.NoError(t, client.New(server.URL).VFS().Write(context.Background(), uuid.NewV4(), "content"))
}

// TestReturnedReadersSurviveLaterRequests는 응답 풀 재사용과 반환 데이터의 수명을 분리합니다.
func TestReturnedReadersSurviveLaterRequests(t *testing.T) {
	id := uuid.NewV4()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/vfs/backup":
			_, _ = w.Write([]byte("backup"))
		case "/vfs/" + id.String():
			_, _ = w.Write([]byte("file"))
		case "/vfs/" + id.String() + "/stat":
			assert.NoError(t, json.NewEncoder(w).Encode(types.MetaRes{Meta: vfs.Meta{ID: id}}))
		default:
			_, _ = w.Write([]byte("{}"))
		}
	}))
	defer server.Close()
	c := client.New(server.URL)
	file, _, err := c.VFS().Read(context.Background(), id)
	require.NoError(t, err)
	defer file.Close()
	backup, err := c.VFS().Backup(context.Background())
	require.NoError(t, err)
	defer backup.Close()
	for range 10 {
		_, err := c.Config(context.Background())
		require.NoError(t, err)
	}
	data, err := io.ReadAll(file)
	require.NoError(t, err)
	require.Equal(t, "file", string(data))
	data, err = io.ReadAll(backup)
	require.NoError(t, err)
	require.Equal(t, "backup", string(data))
}

type zeroStream struct{}

func (zeroStream) Read(p []byte) (int, error) { clear(p); return len(p), nil }

func TestLargeBackupStreamsWithBoundedAllocations(t *testing.T) {
	const size = int64(1 << 30)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer stream-token", r.Header.Get("Authorization"))
		w.Header().Set("Content-Length", fmt.Sprint(size))
		_, err := io.CopyN(w, zeroStream{}, size)
		assert.NoError(t, err)
	}))
	defer server.Close()
	c := client.New(server.URL)
	c.SetToken("stream-token")
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	body, err := c.VFS().Backup(context.Background())
	require.NoError(t, err)
	defer body.Close()
	n, err := io.Copy(io.Discard, body)
	require.NoError(t, err)
	require.Equal(t, size, n)
	runtime.ReadMemStats(&after)
	allocated := after.TotalAlloc - before.TotalAlloc
	t.Logf("1 GiB backup allocated %d bytes", allocated)
	require.Less(t, allocated, uint64(64<<20))
}
