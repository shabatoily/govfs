// Package handlers는 HTTP 요청을 처리하고 응답을 반환하는 핸들러를 제공합니다.
package handlers

import (
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"os"
	"strconv"
	"strings"
	"time"
	"uuid"

	"github.com/gofiber/fiber/v3"
	"github.com/shabatoily/govfs/internal/server/services"
	"github.com/shabatoily/govfs/internal/types"
)

const headerXClientID = "X-Client-ID"
const vfsDeleteAction = "vfs.delete"

// VfsHandler는 가상 파일 시스템(VFS) 관련 HTTP 요청을 처리하는 핸들러입니다.
type VfsHandler struct {
	srv     *services.VfsService
	broker  *services.SSEBroker
	user    string
	release func()
}

// List lists files and directories
//
//	@Summary      파일 및 디렉터리 목록 조회
//	@Description  지정된 경로의 하위 파일 및 디렉터리 목록을 가져옵니다.
//	@Tags         vfs
//	@Produce      json
//	@Param        q    query     string  false  "path" default(/)
//	@Param        viewType    query     string  false  "view type" Enums(list,tree)
//	@Success      200  {object}  types.VfsRes{payload=[]types.MetaRes}
//	@Success      200  {object}  types.VfsRes{payload=types.TreeNodeRes}
//	@Failure      400  {string}  string
//	@Failure      401  {string}  string
//	@Failure      404  {string}  string
//	@Failure      500  {string}  string
//	@Security     BearerAuth
//	@Param X-Drive-ID header string false "드라이브 UUID (생략 시 기본 드라이브)"
//	@Router       /vfs [get]
//
// List는 파일 및 디렉토리 목록을 조회하여 반환합니다. (목록형 또는 트리형)
func (h *VfsHandler) List(ctx fiber.Ctx) error {
	q := ctx.Query("q", "/")
	t := ctx.Query("viewType", string(types.ViewTypeList))

	viewType := types.ViewType(t)
	switch viewType {
	case types.ViewTypeList:
		lsRes, err := h.srv.List(q)
		if err != nil {
			return err
		}
		res := types.VfsRes[[]types.MetaRes]{
			ViewType: viewType,
			Path:     q,
			Payload:  lsRes,
		}
		return ctx.Status(fiber.StatusOK).JSON(res)
	case types.ViewTypeTree:
		treeRes, err := h.srv.Tree(q)
		if err != nil {
			return err
		}
		res := types.VfsRes[*types.TreeNodeRes]{
			ViewType: viewType,
			Path:     q,
			Payload:  treeRes,
		}
		return ctx.Status(fiber.StatusOK).JSON(res)
	default:
		return fiber.NewError(fiber.StatusBadRequest, "invalid viewType")
	}
}

// Search는 파일 및 디렉터리를 이름으로 검색합니다.
//
//	@Summary      파일 및 디렉터리 검색
//	@Description  전체 VFS에서 이름에 검색어가 포함된 파일 및 디렉터리를 검색합니다.
//	@Tags         vfs
//	@Produce      json
//	@Param        q    query     string  true  "검색어"
//	@Success      200  {array}   types.MetaRes
//	@Failure      400  {string}  string
//	@Failure      401  {string}  string
//	@Failure      500  {string}  string
//	@Security     BearerAuth
//	@Param X-Drive-ID header string false "드라이브 UUID (생략 시 기본 드라이브)"
//	@Router       /vfs/search [get]
//
// Search는 파일 및 디렉터리 이름을 대소문자 구분 없이 검색합니다.
func (h *VfsHandler) Search(ctx fiber.Ctx) error {
	query := strings.TrimSpace(ctx.Query("q"))
	if query == "" {
		return fiber.NewError(fiber.StatusBadRequest, "missing search query")
	}

	results, err := h.srv.Search(query)
	if err != nil {
		return err
	}
	return ctx.Status(fiber.StatusOK).JSON(results)
}

// Read response file binary
//
//	@Summary      파일 읽기
//	@Description  파일의 바이너리 데이터를 다운로드(스트리밍)합니다.
//	@Tags         vfs
//	@Produce      octet-stream
//	@Param        id    path     string  true  "file id"
//	@Success      200  {file}    binary
//	@Success      206  {file}    binary
//	@Failure      400  {string}  string
//	@Failure      401  {string}  string
//	@Failure      404  {string}  string
//	@Failure      500  {string}  string
//	@Security     BearerAuth
//	@Param X-Drive-ID header string false "드라이브 UUID (생략 시 기본 드라이브)"
//	@Router       /vfs/{id} [get]
//
// Read는 지정된 ID의 파일 바이너리 데이터를 스트리밍 응답으로 반환합니다. (Range 요청 지원)
func (h *VfsHandler) Read(ctx fiber.Ctx) error {
	parsedID, err := fiber.Convert(ctx.Params("id"), uuid.Parse)
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, err.Error())
	}

	file, err := h.srv.Read(parsedID)
	if err != nil {
		return err
	}

	ctx.Set(fiber.HeaderCacheControl, "private, no-store")
	ctx.Set(fiber.HeaderContentType, file.Meta.MIME())
	ctx.Set(fiber.HeaderContentDisposition, fmt.Sprintf(`inline; filename=%q`, file.Meta.Name))

	fileSize := file.Meta.Size

	// 단일 범위 요청을 처리하고 실제 읽기 길이도 제한합니다.
	ctx.Set(fiber.HeaderAcceptRanges, "bytes")
	if ctx.Get(fiber.HeaderRange) != "" {
		ranges, err := ctx.Range(fileSize)
		if err != nil || len(ranges.Ranges) == 0 {
			_ = file.Close()
			ctx.Set(fiber.HeaderContentRange, fmt.Sprintf("bytes */%d", fileSize))
			return ctx.SendStatus(fiber.StatusRequestedRangeNotSatisfiable)
		}
		r := ranges.Ranges[0]
		start := r.Start
		end := r.End
		if end < 0 {
			end = fileSize - 1
		}

		if _, err := file.Seek(start, io.SeekStart); err != nil {
			_ = file.Close()
			return fiber.NewError(fiber.StatusInternalServerError, "failed to seek file")
		}

		contentLength := end - start + 1
		ctx.Status(fiber.StatusPartialContent)
		ctx.Set(fiber.HeaderContentRange, fmt.Sprintf("bytes %d-%d/%d", start, end, fileSize))
		ctx.Set(fiber.HeaderContentLength, strconv.FormatInt(contentLength, 10))
		// 응답 전송이 끝날 때 원본 파일도 닫히도록 Closer를 함께 전달합니다.
		stream := struct {
			io.Reader
			io.Closer
		}{io.LimitReader(file, contentLength), file}
		return ctx.SendStream(&driveStream{Reader: stream, closer: stream, release: h.takeRelease()}, int(contentLength))
	}

	ctx.Set(fiber.HeaderContentLength, strconv.FormatInt(fileSize, 10))
	ctx.Status(fiber.StatusOK)
	return ctx.SendStream(&driveStream{Reader: file, closer: file, release: h.takeRelease()}, int(fileSize))
}

// Stat stat a file or directory
// @Summary      메타데이터 조회
// @Description  파일 또는 디렉터리의 메타데이터를 조회합니다.
// @Tags         vfs
// @Produce      json
// @Param        id    path     string  true  "file id"
// @Success      200  {object}  types.MetaRes
// @Failure      400  {string}  string
// @Failure      401  {string}  string
// @Failure      404  {string}  string
// @Failure      500  {string}  string
// @Security     BearerAuth
// @Param X-Drive-ID header string false "드라이브 UUID (생략 시 기본 드라이브)"
// @Router       /vfs/{id}/stat [get]
// Stat은 지정된 ID의 메타데이터 정보를 조회하여 반환합니다.
func (h *VfsHandler) Stat(ctx fiber.Ctx) error {
	parsedID, err := fiber.Convert(ctx.Params("id"), uuid.Parse)
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, err.Error())
	}

	meta, err := h.srv.Stat(parsedID)
	if err != nil {
		return err
	}

	return ctx.Status(fiber.StatusOK).JSON(meta)
}

// Create creates a new file or directory
// @Summary      생성 (파일/디렉터리)
// @Description  새로운 파일이나 디렉터리를 생성합니다.
// @Tags         vfs
// @Accept       multipart/form-data
// @Produce      plain
// @Param        isDir    formData     string  false  "is directory"
// @Param        name    formData     string  false  "name"
// @Param        file    formData  file    false   "file (isDir=false인 경우 필수)"
// @Success      202  {string}  string "Accepted"
// @Failure      400  {string}  string
// @Failure      401  {string}  string
// @Failure      500  {string}  string
// @Security     BearerAuth
// @Param X-Drive-ID header string false "드라이브 UUID (생략 시 기본 드라이브)"
// @Router       /vfs [post]
// Create은 새로운 파일 또는 디렉토리를 생성합니다. (비동기 처리)
func (h *VfsHandler) Create(ctx fiber.Ctx) error {
	// Fiber의 요청 버퍼는 응답 후 재사용되므로 비동기 작업에 넘길 이름을 복사합니다.
	name := strings.Clone(ctx.FormValue("name"))
	isDir, convErr := fiber.Convert(ctx.FormValue("isDir", "false"), strconv.ParseBool)
	if convErr != nil {
		return fiber.NewError(fiber.StatusBadRequest, convErr.Error())
	}

	if isDir {
		if name == "" {
			return fiber.NewError(fiber.StatusBadRequest, "missing name field for directory creation")
		}

		return h.createResult(ctx, func() (types.SSEMeta, error) {
			meta, err := h.srv.Mkdir(name)
			return types.SSEMeta{ID: meta.ID, Path: meta.Path, Action: "vfs.create"}, err
		})
	}
	// 파일 생성 로직
	formFile, formErr := ctx.FormFile("file")
	if formErr != nil {
		return fiber.NewError(fiber.StatusBadRequest, formErr.Error())
	}

	// name이 제공되지 않으면 파일 이름 사용
	if name == "" {
		name = formFile.Filename
	}

	tempFile, err := copyUploadToTempFile(formFile)
	if err != nil {
		return fiber.NewError(fiber.StatusInternalServerError, err.Error())
	}

	return h.createResult(ctx, func() (types.SSEMeta, error) {
		defer removeUploadTempFile(tempFile)
		meta, err := h.srv.Create(name, tempFile)
		return types.SSEMeta{ID: meta.ID, Path: meta.Path, Action: "vfs.create"}, err
	})
}

func (h *VfsHandler) createResult(ctx fiber.Ctx, do func() (types.SSEMeta, error)) error {
	if ctx.Query("wait") == "true" {
		result, err := do()
		if err != nil {
			return err
		}
		meta, err := h.srv.Stat(result.ID)
		if err != nil {
			return err
		}
		if cid, err := uuid.Parse(ctx.Get(headerXClientID)); err == nil {
			h.broker.Publish(h.user, cid, &types.SSEData{Timestamp: time.Now(), Status: true, Meta: result}, 0)
		}
		return ctx.JSON(meta)
	}
	h.asyncExecute(ctx.Get(headerXClientID), do)
	return ctx.SendStatus(fiber.StatusAccepted)
}

// Write write content to a file
// @Summary      파일 쓰기
// @Description  파일의 내용을 새로운 데이터로 덮어씁니다.
// @Tags         vfs
// @Accept       json
// @Produce      plain
// @Param        id    path     string  true  "file id"
// @Param        content    body    types.WriteReq  true  "content"
// @Success      202  {string}  string "Accepted"
// @Failure      400  {string}  string
// @Failure      401  {string}  string
// @Failure      500  {string}  string
// @Security     BearerAuth
// @Param X-Drive-ID header string false "드라이브 UUID (생략 시 기본 드라이브)"
// @Router       /vfs/{id} [put]
// Write는 파일 내용을 업데이트합니다. (비동기 처리)
func (h *VfsHandler) Write(ctx fiber.Ctx) error {
	parsedID, err := fiber.Convert(ctx.Params("id"), uuid.Parse)
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, err.Error())
	}

	req := new(types.WriteReq)
	err = ctx.Bind().JSON(req)
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "failed to parse request body")
	}

	h.asyncExecute(ctx.Get(headerXClientID), func() (types.SSEMeta, error) {
		meta, err := h.srv.Write(parsedID, strings.NewReader(req.Content))
		return types.SSEMeta{ID: meta.ID, Path: meta.Path, Action: "vfs.write"}, err
	})

	return ctx.SendStatus(fiber.StatusAccepted)
}

// Move rename or move a file or directory
// @Summary      이동 및 이름 변경
// @Description  파일 또는 디렉터리를 새로운 경로로 이동시키거나 이름을 변경합니다.
// @Tags         vfs
// @Accept       json
// @Produce      plain
// @Param        id    path     string  true  "file id"
// @Param        dst   body    types.DstReq  true  "destination"
// @Param        wait  query   bool  false  "완료까지 대기"
// @Success      200  {object} types.MetaRes
// @Failure      409  {string} string "destination conflict"
// @Success      202  {string}  string "Accepted"
// @Failure      400  {string}  string
// @Failure      401  {string}  string
// @Failure      500  {string}  string
// @Security     BearerAuth
// @Param X-Drive-ID header string false "드라이브 UUID (생략 시 기본 드라이브)"
// @Router       /vfs/{id} [patch]
// Move는 파일 또는 디렉토리의 경로를 변경합니다. (비동기 처리)
func (h *VfsHandler) Move(ctx fiber.Ctx) error {
	return h.asyncModify(ctx, "vfs.move", h.srv.Move)
}

// Copy copy a file or directory
// @Summary      복사
// @Description  파일 또는 디렉터리를 새로운 경로로 복사합니다.
// @Tags         vfs
// @Accept       json
// @Produce      plain
// @Param        id    path     string  true  "file id"
// @Param        dst   body    types.DstReq  true  "destination"
// @Param        wait  query   bool  false  "완료까지 대기"
// @Success      200  {object} types.MetaRes
// @Failure      409  {string} string "destination conflict"
// @Success      202  {string}  string "Accepted"
// @Failure      400  {string}  string
// @Failure      401  {string}  string
// @Failure      500  {string}  string
// @Security     BearerAuth
// @Param X-Drive-ID header string false "드라이브 UUID (생략 시 기본 드라이브)"
// @Router       /vfs/{id}/copy [post]
// Copy는 파일 또는 디렉토리를 지정된 경로로 복사합니다. (비동기 처리)
func (h *VfsHandler) Copy(ctx fiber.Ctx) error {
	return h.asyncModify(ctx, "vfs.copy", h.srv.Copy)
}

// Delete delete a file or directory
// @Summary      삭제
// @Description  지정된 파일 또는 디렉터리를 삭제합니다.
// @Tags         vfs
// @Produce      plain
// @Param        id    path     string  true  "file id"
// @Success      202  {string}  string "Accepted"
// @Failure      400  {string}  string
// @Failure      401  {string}  string
// @Failure      500  {string}  string
// @Security     BearerAuth
// @Param X-Drive-ID header string false "드라이브 UUID (생략 시 기본 드라이브)"
// @Router       /vfs/{id} [delete]
// Delete는 지정된 ID의 파일 또는 디렉토리를 삭제합니다. (비동기 처리)
func (h *VfsHandler) Delete(ctx fiber.Ctx) error {
	parsedID, err := fiber.Convert(ctx.Params("id"), uuid.Parse)
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, err.Error())
	}

	h.asyncExecute(ctx.Get(headerXClientID), func() (types.SSEMeta, error) {
		meta, statErr := h.srv.Stat(parsedID)
		if statErr != nil {
			return types.SSEMeta{ID: parsedID, Action: vfsDeleteAction}, statErr
		}
		err := h.srv.Delete(parsedID)
		return types.SSEMeta{ID: parsedID, Path: meta.Path, Action: vfsDeleteAction}, err
	})

	return ctx.SendStatus(fiber.StatusAccepted)
}

// WriteComments write comments to a file
// @Summary      주석(코멘트) 작성
// @Description  파일 또는 디렉터리에 부가적인 코멘트를 작성합니다.
// @Tags         vfs
// @Accept       json
// @Produce      plain
// @Param        id    		path     string  true  "file id"
// @Param        comment    body    types.WriteCommentReq  true  "comment"
// @Success      202  {string}  string "Accepted"
// @Failure      400  {string}  string
// @Failure      401  {string}  string
// @Failure      500  {string}  string
// @Security     BearerAuth
// @Param X-Drive-ID header string false "드라이브 UUID (생략 시 기본 드라이브)"
// @Router       /vfs/{id}/comments [patch]
// WriteComments는 파일 또는 디렉토리에 설명을 추가/수정합니다. (비동기 처리)
func (h *VfsHandler) WriteComments(ctx fiber.Ctx) error {
	parsedID, err := fiber.Convert(ctx.Params("id"), uuid.Parse)
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, err.Error())
	}

	req := new(types.WriteCommentReq)
	if err = ctx.Bind().JSON(req); err != nil || req.Comment == "" {
		return fiber.NewError(fiber.StatusBadRequest, "invalid JSON body")
	}

	h.asyncExecute(ctx.Get(headerXClientID), func() (types.SSEMeta, error) {
		meta, err := h.srv.WriteComments(parsedID, req.Comment)
		return types.SSEMeta{ID: meta.ID, Path: meta.Path, Action: "vfs.write-comments"}, err
	})

	return ctx.SendStatus(fiber.StatusAccepted)
}

// Backup backup all file
// @Summary      전체 백업
// @Description  전체 가상 파일 시스템의 데이터를 백업 파일(tar.gz)로 다운로드합니다.
// @Tags         vfs
// @Produce      octet-stream
// @Success      200  {file}	 string
// @Failure      401  {string}  string
// @Failure      500  {string}  string
// @Security     BearerAuth
// @Param X-Drive-ID header string false "드라이브 UUID (생략 시 기본 드라이브)"
// @Router       /vfs/backup [post]
// Backup은 전체 VFS 데이터를 tar.gz 파일 형식으로 스트리밍 다운로드합니다.
func (h *VfsHandler) Backup(ctx fiber.Ctx) error {
	backupFilename := fmt.Sprintf("backup_%s.tar.gz", time.Now().Format("2006-01-02_15-04-05"))

	ctx.Set(fiber.HeaderContentDisposition, "attachment; filename="+backupFilename)

	r, w := io.Pipe()

	release := h.takeRelease()
	go func() {
		defer release()
		_ = w.CloseWithError(h.srv.Backup(w))
	}()

	return ctx.Status(fiber.StatusOK).SendStream(r)
}

// Restore restore all file
// @Summary      전체 복구
// @Description  업로드된 백업 파일을 통해 파일 시스템을 복구합니다.
// @Tags         vfs
// @Accept       multipart/form-data
// @Produce      plain
// @Param        file    formData  file    true    "file"
// @Success      200  {string}  string
// @Failure      400  {string}  string
// @Failure      401  {string}  string
// @Failure      500  {string}  string
// @Security     BearerAuth
// @Param X-Drive-ID header string false "드라이브 UUID (생략 시 기본 드라이브)"
// @Router       /vfs/restore [post]
// Restore는 업로드된 백업 파일로부터 VFS 데이터를 복구합니다.
func (h *VfsHandler) Restore(ctx fiber.Ctx) error {
	formFile, err := ctx.FormFile("file")
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, "missing file field for restore")
	}

	file, err := formFile.Open()
	if err != nil {
		return err
	}
	defer file.Close()

	if err := h.srv.Restore(file); err != nil {
		return err
	}

	return ctx.SendStatus(fiber.StatusOK)
}

// NewVfsHandler는 새로운 VfsHandler 인스턴스를 생성합니다.
func NewVfsHandler(srv *services.VfsService, broker *services.SSEBroker, release func(), user ...string) *VfsHandler {
	handler := &VfsHandler{srv: srv, broker: broker, release: release}
	if len(user) > 0 {
		handler.user = user[0]
	}
	return handler
}

// parseDstReq는 요청 구조체에서 대상 경로 정보(DstReq)를 파싱합니다.
func parseDstReq(ctx fiber.Ctx) (*types.DstReq, error) {
	req := new(types.DstReq)
	if err := ctx.Bind().JSON(req); err != nil {
		return nil, err
	}
	if req.Name == "" {
		return nil, fiber.NewError(fiber.StatusBadRequest, "missing name")
	}
	return req, nil
}

// ModifyFunc는 VFS 아이템을 수정(이동, 복사 등)하는 함수의 시그니처입니다.
type ModifyFunc func(id uuid.UUID, dst string, replaceID ...uuid.UUID) (types.MetaRes, error)

func (h *VfsHandler) asyncModify(ctx fiber.Ctx, action string, fn ModifyFunc) error {
	parsedID, err := fiber.Convert(ctx.Params("id"), uuid.Parse)
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, err.Error())
	}

	req, err := parseDstReq(ctx)
	if err != nil {
		return fiber.NewError(fiber.StatusBadRequest, err.Error())
	}

	// 기본 이동은 덮어쓰고, 충돌 확인을 요청한 클라이언트에만 대상 조건을 전달합니다.
	var replaceID []uuid.UUID
	if req.CheckConflict || req.ReplaceID != uuid.Nil() {
		replaceID = []uuid.UUID{req.ReplaceID}
	}

	// WebUI는 완료 응답으로 충돌을 처리하고, 기존 클라이언트는 비동기 방식을 유지합니다.
	if ctx.Query("wait") == "true" {
		source, err := h.srv.Stat(parsedID)
		if err != nil {
			return err
		}
		m, err := fn(parsedID, req.Name, replaceID...)
		if err != nil {
			return err
		}
		if cid, err := uuid.Parse(ctx.Get(headerXClientID)); err == nil {
			h.broker.Publish(h.user, cid, &types.SSEData{
				Timestamp: time.Now(), Status: true,
				Meta: types.SSEMeta{ID: m.ID, Path: m.Path, OldPath: source.Path, Action: action},
			}, 0)
		}
		return ctx.JSON(m)
	}
	h.asyncExecute(ctx.Get(headerXClientID), func() (types.SSEMeta, error) {
		m, err := fn(parsedID, req.Name, replaceID...)
		return types.SSEMeta{ID: m.ID, Path: m.Path, Action: action}, err
	})

	return ctx.SendStatus(fiber.StatusAccepted)
}

func (h *VfsHandler) asyncExecute(clientID string, do func() (types.SSEMeta, error)) {
	cid, notifyErr := uuid.Parse(clientID)
	release := h.takeRelease()
	go func() {
		defer release()
		meta, err := do()
		if notifyErr != nil {
			return
		}

		data := &types.SSEData{Timestamp: time.Now(), Status: err == nil, Meta: meta}
		if err != nil {
			data.Message = err.Error()
		}
		h.broker.Publish(h.user, cid, data, 0)
	}()
}

func copyUploadToTempFile(formFile *multipart.FileHeader) (*os.File, error) {
	file, openErr := formFile.Open()
	if openErr != nil {
		return nil, openErr
	}
	tempFile, tempErr := os.CreateTemp("", "govfs-upload-*")
	if tempErr != nil {
		_ = file.Close()
		return nil, tempErr
	}
	_, copyErr := io.Copy(tempFile, file)
	if err := errors.Join(copyErr, file.Close()); err != nil {
		removeUploadTempFile(tempFile)
		return nil, err
	}
	if _, seekErr := tempFile.Seek(0, io.SeekStart); seekErr != nil {
		removeUploadTempFile(tempFile)
		return nil, seekErr
	}
	return tempFile, nil
}

func removeUploadTempFile(file *os.File) {
	path := file.Name()
	_ = file.Close()
	_ = os.Remove(path)
}

// Close는 핸들러가 보유한 드라이브 사용을 종료합니다.
func (h *VfsHandler) Close() {
	h.takeRelease()()
}

// takeRelease는 사용 종료 책임을 비동기 작업이나 스트림으로 넘깁니다.
func (h *VfsHandler) takeRelease() func() {
	release := h.release
	h.release = nil
	if release == nil {
		return func() {}
	}
	return release
}

type driveStream struct {
	io.Reader
	closer  io.Closer
	release func()
}

func (s *driveStream) Close() error {
	defer s.release()
	return s.closer.Close()
}
