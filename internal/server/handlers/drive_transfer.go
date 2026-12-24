package handlers

import (
	"errors"
	"strings"
	"time"
	"uuid"

	"github.com/gofiber/fiber/v3"
	vfs "github.com/shabatoily/govfs"
	"github.com/shabatoily/govfs/internal/server/middlewares"
	"github.com/shabatoily/govfs/internal/server/services"
	"github.com/shabatoily/govfs/internal/types"
)

type driveTransferHandler struct {
	manager *services.DriveManager
	broker  *services.SSEBroker
}

func NewDriveTransferHandler(manager *services.DriveManager, broker *services.SSEBroker) fiber.Handler {
	h := driveTransferHandler{manager: manager, broker: broker}
	return h.transfer
}

// @Summary 다른 드라이브로 파일 또는 디렉터리 복사·이동
// @Tags vfs
// @Accept json
// @Produce json
// @Security BearerAuth
// @Param X-Drive-ID header string false "원본 드라이브 UUID (생략 시 기본 드라이브)"
// @Param id path string true "원본 파일 또는 디렉터리 UUID"
// @Param request body types.DriveTransferReq true "전송 정보"
// @Success 201 {object} types.DriveTransferRes
// @Failure 400,401,404,409,500 {string} string
// @Router /vfs/{id}/transfer [post]
func (h driveTransferHandler) transfer(c fiber.Ctx) error {
	user, ok := middlewares.CurrentUser(c)
	if !ok {
		return fiber.ErrUnauthorized
	}
	id, err := parseDriveID(c.Params("id"))
	if err != nil {
		return err
	}
	var req types.DriveTransferReq
	if decodeErr := decodeDrive(c, &req); decodeErr != nil {
		return decodeErr
	}
	if req.DestinationDriveID == uuid.Nil() || (req.Operation != "copy" && req.Operation != "move") ||
		strings.ContainsAny(req.DestinationPath, "\\\x00") {
		return fiber.ErrBadRequest
	}
	source, err := AcquireDrive(c, h.manager, user.ID)
	if err != nil {
		return err
	}
	defer source.Release()
	dst, err := h.manager.AcquireSelected(user.ID, req.DestinationDriveID)
	if err != nil {
		return driveError(err)
	}
	defer dst.Release()
	return h.run(c, source, dst, services.FileTransfer{ID: id, Path: req.DestinationPath, Move: req.Operation == "move"})
}

func (h driveTransferHandler) run(c fiber.Ctx, src, dst services.DriveSelection, req services.FileTransfer) error {
	user, _ := middlewares.CurrentUser(c)
	result, err := src.TransferFile(c.Context(), dst, req)
	switch {
	case errors.Is(err, services.ErrSourceChanged):
		return fiber.ErrConflict
	case errors.Is(err, vfs.ErrNotSupported):
		return fiber.NewError(fiber.StatusUnprocessableEntity, "cross-drive transfers require a regular file")
	case err != nil:
		return err
	}
	h.broker.Broadcast(DriveEventScope(user.ID, dst.ID), &types.SSEData{
		Timestamp: time.Now(), Status: true,
		Meta: types.SSEMeta{ID: result.Destination.ID, Path: result.Destination.Path, Action: "vfs.copy"},
	}, 0)
	if result.SourceRemoved {
		h.broker.Broadcast(DriveEventScope(user.ID, src.ID), &types.SSEData{
			Timestamp: time.Now(), Status: true,
			Meta: types.SSEMeta{ID: req.ID, Path: result.SourcePath, Action: vfsDeleteAction},
		}, 0)
	}
	return c.Status(fiber.StatusCreated).JSON(types.DriveTransferRes{
		TransferID:    result.TransferID,
		Destination:   types.MetaRes{Meta: result.Destination, URL: "/vfs/" + result.Destination.ID.String()},
		SourceRemoved: result.SourceRemoved,
		Warning:       result.Warning,
	})
}
