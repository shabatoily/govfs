// Package client는 govfs 서버와 통신하기 위한 API 클라이언트를 제공합니다.
package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"uuid"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/client"
	"github.com/shabatoily/govfs/internal/types"
)

// VFSClient는 가상 파일 시스템(VFS) 연산 및 파일 전송 API 통신을 담당하는 클라이언트입니다.
type VFSClient struct {
	*baseClient
}

// List는 VFS의 파일 및 디렉토리 목록을 조회합니다.
func (c *VFSClient) List(ctx context.Context, q string) ([]types.MetaRes, error) {
	u := fmt.Sprintf("/vfs?q=%s", url.QueryEscape(q))
	resp, err := c.c.Get(u, client.Config{Ctx: ctx})
	if err != nil {
		return nil, err
	}

	var res types.VfsRes[[]types.MetaRes]
	if checkErr := checkResponse(resp, fiber.StatusOK, &res); checkErr != nil {
		return nil, checkErr
	}

	return res.Payload, nil
}

// Search는 파일 및 디렉터리를 이름으로 검색합니다.
func (c *VFSClient) Search(ctx context.Context, query string) ([]types.MetaRes, error) {
	resp, err := c.c.Get("/vfs/search?q="+url.QueryEscape(query), client.Config{Ctx: ctx})
	if err != nil {
		return nil, err
	}

	var res []types.MetaRes
	if checkErr := checkResponse(resp, fiber.StatusOK, &res); checkErr != nil {
		return nil, checkErr
	}
	return res, nil
}

// Read는 파일의 데이터와 메타데이터를 함께 조회합니다.
// Read의 반환 스트림은 호출자가 닫아야 합니다.
func (c *VFSClient) Read(ctx context.Context, id uuid.UUID) (io.ReadCloser, types.MetaRes, error) {
	meta, err := c.Stat(ctx, id)
	if err != nil {
		return nil, types.MetaRes{}, err
	}
	reader, err := c.stream(ctx, http.MethodGet, "/vfs/"+id.String())
	return reader, meta, err
}

// Stat은 파일 또는 디렉토리의 상세 정보를 조회합니다.
func (c *VFSClient) Stat(ctx context.Context, id uuid.UUID) (types.MetaRes, error) {
	u := fmt.Sprintf("/vfs/%s/stat", id.String())
	resp, err := c.c.Get(u, client.Config{Ctx: ctx})
	if err != nil {
		return types.MetaRes{}, err
	}

	var meta types.MetaRes
	if checkErr := checkResponse(resp, fiber.StatusOK, &meta); checkErr != nil {
		return types.MetaRes{}, checkErr
	}

	return meta, nil
}

// Tree는 계층적인 디렉토리 구조를 트리 형태로 조회합니다.
func (c *VFSClient) Tree(ctx context.Context, vfsPath string) (*types.TreeNodeRes, error) {
	u := fmt.Sprintf("/vfs?q=%s&viewType=tree", url.QueryEscape(vfsPath))
	resp, err := c.c.Get(u, client.Config{Ctx: ctx})
	if err != nil {
		return nil, err
	}

	var res types.VfsRes[*types.TreeNodeRes]
	if checkErr := checkResponse(resp, fiber.StatusOK, &res); checkErr != nil {
		return nil, checkErr
	}

	return res.Payload, nil
}

// CreateDir은 새로운 디렉토리를 생성합니다.
func (c *VFSClient) CreateDir(ctx context.Context, name string, wait ...bool) error {
	endpoint, status := creationResponse(wait)

	// 파일 없이도 기존 API와 동일한 멀티파트 형식을 사용합니다.
	resp, err := c.c.R().SetContext(ctx).
		SetFormDataWithMap(map[string]string{"isDir": "true", "name": name}).
		AddFiles().Post(endpoint)
	if err != nil {
		return err
	}

	return checkResponse[*any](resp, status, nil)
}

// CreateFile은 새로운 파일을 업로드하여 생성합니다.
func (c *VFSClient) CreateFile(ctx context.Context, name string, r io.ReadCloser, wait ...bool) error {
	endpoint, status := creationResponse(wait)

	file := &client.File{}
	file.SetFieldName("file")
	file.SetName(path.Base(name))
	// Fiber가 reader를 닫아도 호출자가 전달한 파일의 소유권은 유지합니다.
	file.SetReader(io.NopCloser(r))
	resp, err := c.c.R().SetContext(ctx).
		SetFormDataWithMap(map[string]string{"isDir": "false", "name": name}).
		AddFiles(file).Post(endpoint)
	if err != nil {
		return err
	}

	return checkResponse[*any](resp, status, nil)
}

func creationResponse(wait []bool) (string, int) {
	if len(wait) > 0 && wait[0] {
		return "/vfs?wait=true", fiber.StatusOK
	}
	return "/vfs", fiber.StatusAccepted
}

// Write는 기존 파일의 내용을 덮어씁니다. (비동기 처리)
func (c *VFSClient) Write(ctx context.Context, id uuid.UUID, content string) error {
	cfg, err := createJSONConfig(ctx, types.WriteReq{Content: content})
	if err != nil {
		return err
	}

	resp, err := c.c.Put("/vfs/"+id.String(), cfg)
	if err != nil {
		return err
	}

	return checkResponse[*any](resp, fiber.StatusAccepted, nil)
}

// Move는 파일 또는 디렉토리의 이름을 변경하거나 다른 경로로 이동시킵니다. (비동기 처리)
func (c *VFSClient) Move(ctx context.Context, id uuid.UUID, dstName string) error {
	cfg, err := createJSONConfig(ctx, types.DstReq{Name: dstName})
	if err != nil {
		return err
	}

	// Move는 파싱할 응답 본문을 반환하지 않으므로 nil을 전달합니다.
	resp, err := c.c.Patch("/vfs/"+id.String(), cfg)
	if err != nil {
		return err
	}

	return checkResponse[*any](resp, fiber.StatusAccepted, nil)
}

// Copy는 파일 또는 디렉토리를 지정된 경로로 복사합니다. (비동기 처리)
func (c *VFSClient) Copy(ctx context.Context, id uuid.UUID, dstName string) error {
	cfg, err := createJSONConfig(ctx, types.DstReq{Name: dstName})
	if err != nil {
		return err
	}

	resp, err := c.c.Post("/vfs/"+id.String()+"/copy", cfg)
	if err != nil {
		return err
	}

	return checkResponse[*any](resp, fiber.StatusAccepted, nil)
}

// Transfer는 파일을 다른 드라이브에 복사하거나 이동합니다.
func (c *VFSClient) Transfer(ctx context.Context, id uuid.UUID, req types.DriveTransferReq) (types.DriveTransferRes, error) {
	cfg, err := createJSONConfig(ctx, req)
	if err != nil {
		return types.DriveTransferRes{}, err
	}
	resp, err := c.c.Post("/vfs/"+id.String()+"/transfer", cfg)
	if err != nil {
		return types.DriveTransferRes{}, err
	}
	var result types.DriveTransferRes
	if checkErr := checkResponse(resp, fiber.StatusCreated, &result); checkErr != nil {
		return types.DriveTransferRes{}, checkErr
	}
	return result, nil
}

// Delete는 파일 또는 디렉토리를 삭제합니다. (비동기 처리)
func (c *VFSClient) Delete(ctx context.Context, id uuid.UUID) error {
	resp, err := c.c.Delete("/vfs/"+id.String(), client.Config{Ctx: ctx})
	if err != nil {
		return err
	}

	return checkResponse[*any](resp, fiber.StatusAccepted, nil)
}

// WriteComments는 항목에 대한 부가 설명을 추가합니다. (비동기 처리)
func (c *VFSClient) WriteComments(ctx context.Context, id uuid.UUID, comment string) error {
	cfg, err := createJSONConfig(ctx, types.WriteCommentReq{Comment: comment})
	if err != nil {
		return err
	}

	resp, err := c.c.Patch("/vfs/"+id.String()+"/comments", cfg)
	if err != nil {
		return err
	}

	return checkResponse[*any](resp, fiber.StatusAccepted, nil)
}

// Backup은 전체 VFS 데이터를 백업 파일로 받아옵니다.
// Backup의 반환 스트림은 호출자가 닫아야 합니다.
func (c *VFSClient) Backup(ctx context.Context) (io.ReadCloser, error) {
	return c.stream(ctx, http.MethodPost, "/vfs/backup")
}

func (c *VFSClient) stream(ctx context.Context, method, endpoint string) (io.ReadCloser, error) {
	c.mu.RLock()
	serverURL, token, driveID := c.url, c.token, c.driveID
	c.mu.RUnlock()
	req, err := http.NewRequestWithContext(ctx, method, serverURL+endpoint, http.NoBody)
	if err != nil {
		return nil, err
	}
	if method == http.MethodPost {
		req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
	}
	if token != "" && token != disabledToken {
		req.Header.Set(fiber.HeaderAuthorization, "Bearer "+token)
	}
	if driveID != "" {
		req.Header.Set("X-Drive-ID", driveID)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, errors.Join(fmt.Errorf("unexpected status code: %d", resp.StatusCode), resp.Body.Close())
	}
	return resp.Body, nil
}

// Restore는 백업 파일로부터 VFS 데이터를 복구합니다.
func (c *VFSClient) Restore(ctx context.Context, file io.ReadCloser) error {
	f := &client.File{}
	f.SetFieldName("file")
	f.SetReader(file)
	f.SetName("backup")

	resp, err := c.c.Post("/vfs/restore", client.Config{
		Ctx:  ctx,
		File: []*client.File{f},
	})
	if err != nil {
		return err
	}

	return checkResponse[*any](resp, fiber.StatusOK, nil)
}

// Rotate는 선택한 Badger 드라이브의 암호화 키를 교체합니다.
func (c *VFSClient) Rotate(ctx context.Context, newKey string) error {
	cfg, err := createJSONConfig(ctx, map[string]string{"key": newKey})
	if err != nil {
		return err
	}

	resp, err := c.c.Post("/badger/rotate", cfg)
	if err != nil {
		return err
	}

	if resp.StatusCode() == fiber.StatusNotImplemented {
		resp.Close()
		return errors.New("key rotation is only supported for Badger drives; use --drive to select a Badger drive")
	}

	return checkResponse[*any](resp, fiber.StatusAccepted, nil)
}
