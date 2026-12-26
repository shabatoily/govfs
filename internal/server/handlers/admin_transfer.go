package handlers

import (
	"errors"
	"uuid"

	"github.com/gofiber/fiber/v3"
	"github.com/shabatoily/govfs/internal/server/services"
	"github.com/shabatoily/govfs/internal/types"
)

// Transfers는 미완료 드라이브 전송을 반환합니다.
// @Summary 미완료 드라이브 전송
// @Tags admin
// @Success 200 {array} types.DriveTransferStatusRes
// @Failure 401,403,500 {string} string
// @Security BearerAuth
// @Router /admin/transfers [get]
func (h *AdminHandler) Transfers(c fiber.Ctx) error {
	transfers, err := h.drives.PendingTransfers()
	if err != nil {
		return err
	}
	response := make([]types.DriveTransferStatusRes, 0, len(transfers))
	for _, transfer := range transfers {
		response = append(response, types.DriveTransferStatusRes{
			ID: transfer.ID, OwnerID: transfer.OwnerID, SourceDriveID: transfer.SourceDriveID,
			DestinationID: transfer.DestinationID, SourcePath: transfer.SourcePath,
			DestinationPath: transfer.DestinationPath, Operation: transfer.Operation, State: transfer.State,
			CreatedAt: transfer.CreatedAt, UpdatedAt: transfer.UpdatedAt,
		})
	}
	return c.JSON(response)
}

// RecoverTransfer는 지정한 전송을 다시 검증하고 완료를 시도합니다.
// @Summary 드라이브 전송 복구 재시도
// @Tags admin
// @Param id path string true "전송 UUID"
// @Success 204
// @Failure 400,401,403,404,409,500 {string} string
// @Security BearerAuth
// @Router /admin/transfers/{id}/recover [post]
func (h *AdminHandler) RecoverTransfer(c fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.ErrBadRequest
	}
	if err := h.drives.RecoverTransfer(c.Context(), id); err != nil {
		return transferRecoveryError(err)
	}
	return c.SendStatus(fiber.StatusNoContent)
}

// AcknowledgeTransfer는 원본과 대상 데이터를 보존하고 확인 완료된 저널만 제거합니다.
// @Summary 변경된 원본 전송 확인 처리
// @Tags admin
// @Param id path string true "전송 UUID"
// @Success 204
// @Failure 400,401,403,404,409,500 {string} string
// @Security BearerAuth
// @Router /admin/transfers/{id}/acknowledge [post]
func (h *AdminHandler) AcknowledgeTransfer(c fiber.Ctx) error {
	id, err := uuid.Parse(c.Params("id"))
	if err != nil {
		return fiber.ErrBadRequest
	}
	if err := h.drives.AcknowledgeTransfer(id); err != nil {
		return transferRecoveryError(err)
	}
	return c.SendStatus(fiber.StatusNoContent)
}

func transferRecoveryError(err error) error {
	switch {
	case errors.Is(err, services.ErrNotFound):
		return fiber.ErrNotFound
	case errors.Is(err, services.ErrSourceChanged), errors.Is(err, services.ErrTransferState):
		return fiber.ErrConflict
	default:
		return err
	}
}
