package handlers

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"uuid"

	db "github.com/dgraph-io/badger/v4"
	"github.com/gofiber/fiber/v3"
	"github.com/shabatoily/govfs/internal/server/middlewares"
	"github.com/shabatoily/govfs/internal/server/services"
	"github.com/shabatoily/govfs/pkg/drivers"
)

type CreateDriveReq struct {
	Name   string             `json:"name"`
	Driver drivers.DriverType `json:"driver" enums:"bbolt,badger,localstorage"`
}

type RenameDriveReq struct {
	Name string `json:"name"`
}

type DriveListRes struct {
	Drives         []services.Drive `json:"drives"`
	DefaultDriveID uuid.UUID        `json:"defaultDriveId" swaggertype:"string"`
}

type driveHandler struct {
	store   *services.DriveStore
	manager *services.DriveManager
}

func RegisterDriveRoutes(r fiber.Router, store *services.DriveStore, manager *services.DriveManager) {
	h := driveHandler{store, manager}
	r.Get("/", driveRoute(h.list)).Name("list")
	r.Post("/", driveRoute(h.create)).Name("create")
	r.Get("/:id", driveRoute(h.get)).Name("get")
	r.Patch("/:id", driveRoute(h.rename)).Name("rename")
	r.Delete("/:id", driveRoute(h.remove)).Name("delete")
	r.Put("/:id/default", driveRoute(h.setDefault)).Name("default")
	r.Get("/:id/stats", driveRoute(h.stats)).Name("stats")
}

func driveError(err error) error {
	var httpErr *fiber.Error
	switch {
	case err == nil, errors.As(err, &httpErr):
		return err
	case errors.Is(err, services.ErrNotFound):
		return fiber.ErrNotFound
	case errors.Is(err, services.ErrInvalidDrive):
		return fiber.ErrBadRequest
	case errors.Is(err, services.ErrAlreadyExists), errors.Is(err, services.ErrDriveLimit), errors.Is(err, services.ErrDefaultDrive),
		errors.Is(err, services.ErrDriveDeleting), errors.Is(err, db.ErrConflict):
		return fiber.ErrConflict
	default:
		return fiber.ErrInternalServerError
	}
}

func parseDriveID(raw string) (uuid.UUID, error) {
	id, err := uuid.Parse(raw)
	if err != nil || id == uuid.Nil() {
		return uuid.Nil(), fiber.NewError(fiber.StatusBadRequest, "invalid drive id")
	}
	return id, nil
}

// 헤더를 생략한 경우에만 기본 드라이브로 연결한다.
func SelectionID(c fiber.Ctx) (uuid.UUID, error) {
	values := c.Request().Header.PeekAll("X-Drive-ID")
	if len(values) > 1 {
		return uuid.Nil(), fiber.ErrBadRequest
	}
	if len(values) == 1 {
		return parseDriveID(string(values[0]))
	}
	return uuid.Nil(), nil
}

func AcquireDrive(c fiber.Ctx, m *services.DriveManager, owner uuid.UUID) (services.DriveSelection, error) {
	id, err := SelectionID(c)
	if err != nil {
		return services.DriveSelection{}, err
	}
	selection, err := m.AcquireSelected(owner, id)
	if err == nil {
		middlewares.SetAuditDrive(c, selection.ID)
	}
	return selection, driveError(err)
}

func DriveEventScope(owner, id uuid.UUID) string { return owner.String() + "/" + id.String() }

func ScopeDriveEvents(m *services.DriveManager) fiber.Handler {
	return func(c fiber.Ctx) error {
		user, ok := middlewares.CurrentUser(c)
		if !ok {
			return fiber.ErrUnauthorized
		}
		id, err := SelectionID(c)
		if err != nil {
			return err
		}
		// EventSource는 사용자 정의 헤더를 지원하지 않는다.
		values := c.Request().URI().QueryArgs().PeekMulti("driveId")
		if len(values) > 1 || len(values) == 1 && len(c.Request().Header.PeekAll("X-Drive-ID")) > 0 {
			return fiber.ErrBadRequest
		}
		if len(values) == 1 {
			id, err = parseDriveID(string(values[0]))
			if err != nil {
				return err
			}
		}
		d, err := m.ResolveDrive(user.ID, id)
		if err != nil {
			return driveError(err)
		}
		middlewares.SetAuditDrive(c, d.ID)
		c.Set("X-Drive-ID", d.ID.String())
		c.Locals(sseDriveScopeKey, DriveEventScope(user.ID, d.ID))
		return c.Next()
	}
}

func driveRoute(fn func(fiber.Ctx, uuid.UUID, uuid.UUID) error) fiber.Handler {
	return func(c fiber.Ctx) error {
		user, ok := middlewares.CurrentUser(c)
		if !ok {
			return fiber.ErrUnauthorized
		}
		var id uuid.UUID
		if raw := c.Params("id"); raw != "" {
			var err error
			id, err = parseDriveID(raw)
			if err != nil {
				return err
			}
		}
		err := fn(c, user.ID, id)
		if err == nil && id != uuid.Nil() {
			middlewares.SetAuditDrive(c, id)
		}
		return driveError(err)
	}
}

// @Summary 내 드라이브 목록과 기본값 조회
// @Tags drives
// @Security BearerAuth
// @Success 200 {object} DriveListRes
// @Failure 400,401,404,409,500 {string} string
// @Router /drives [get]
func (h driveHandler) list(c fiber.Ctx, owner, _ uuid.UUID) error {
	list, id, err := h.store.ListWithDefault(owner)
	if err != nil {
		return err
	}
	return c.JSON(DriveListRes{Drives: list, DefaultDriveID: id})
}

// @Summary 드라이브 조회
// @Tags drives
// @Security BearerAuth
// @Param id path string true "드라이브 UUID"
// @Success 200 {object} services.Drive
// @Failure 400,401,404,409,500 {string} string
// @Router /drives/{id} [get]
func (h driveHandler) get(c fiber.Ctx, owner, id uuid.UUID) error {
	d, err := h.store.Get(owner, id)
	if err != nil {
		return err
	}
	return c.JSON(d)
}

func decodeDrive(c fiber.Ctx, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(c.Body()))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil || dec.Decode(new(any)) != io.EOF {
		return fiber.ErrBadRequest
	}
	return nil
}

// @Summary 드라이브 생성
// @Tags drives
// @Security BearerAuth
// @Accept json
// @Param request body CreateDriveReq true "드라이브 정보"
// @Success 201 {object} services.Drive
// @Failure 400,401,404,409,500 {string} string
// @Router /drives [post]
func (h driveHandler) create(c fiber.Ctx, owner, _ uuid.UUID) error {
	var req CreateDriveReq
	if err := decodeDrive(c, &req); err != nil {
		return err
	}
	d, err := h.store.Create(owner, req.Name, req.Driver)
	if err != nil {
		return err
	}
	middlewares.SetAuditDrive(c, d.ID)
	return c.Status(fiber.StatusCreated).JSON(d)
}

// @Summary 드라이브 이름 변경 (엔진 변경 불가)
// @Tags drives
// @Security BearerAuth
// @Param id path string true "드라이브 UUID"
// @Accept json
// @Param request body RenameDriveReq true "드라이브 정보"
// @Success 200 {object} services.Drive
// @Failure 400,401,404,409,500 {string} string
// @Router /drives/{id} [patch]
func (h driveHandler) rename(c fiber.Ctx, owner, id uuid.UUID) error {
	var req RenameDriveReq
	if err := decodeDrive(c, &req); err != nil {
		return err
	}
	if err := h.store.Rename(owner, id, req.Name); err != nil {
		return err
	}
	return h.get(c, owner, id)
}

// @Summary 기본 드라이브 지정
// @Tags drives
// @Security BearerAuth
// @Param id path string true "드라이브 UUID"
// @Success 204
// @Failure 400,401,404,409,500 {string} string
// @Router /drives/{id}/default [put]
func (h driveHandler) setDefault(c fiber.Ctx, owner, id uuid.UUID) error {
	if err := h.store.SetDefault(owner, id); err != nil {
		return err
	}
	return c.SendStatus(fiber.StatusNoContent)
}

// @Summary 기본 드라이브를 제외한 드라이브와 모든 파일 삭제
// @Tags drives
// @Security BearerAuth
// @Param id path string true "드라이브 UUID"
// @Success 204
// @Failure 400,401,404,409,500 {string} string
// @Router /drives/{id} [delete]
func (h driveHandler) remove(c fiber.Ctx, owner, id uuid.UUID) error {
	if err := h.manager.Delete(owner, id); err != nil {
		return err
	}
	return c.SendStatus(fiber.StatusNoContent)
}

// @Summary 드라이브별 항목 수와 사용량 조회
// @Tags drives
// @Security BearerAuth
// @Param id path string true "드라이브 UUID"
// @Success 200 {object} types.StorageStatRes
// @Failure 400,401,404,409,500 {string} string
// @Router /drives/{id}/stats [get]
func (h driveHandler) stats(c fiber.Ctx, owner, id uuid.UUID) error {
	stats, _, err := h.manager.DriveStats(owner, id)
	if err != nil {
		return err
	}
	return c.JSON(stats)
}
