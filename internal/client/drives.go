package client

import (
	"context"
	"uuid"

	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/client"
)

type DriveInfo struct {
	ID     uuid.UUID `json:"id"`
	Name   string    `json:"name"`
	Driver string    `json:"driver"`
	Status string    `json:"status"`
}

type DriveList struct {
	Drives         []DriveInfo `json:"drives"`
	DefaultDriveID uuid.UUID   `json:"defaultDriveId"`
}

func (c *Client) Drives(ctx context.Context) (DriveList, error) {
	var list DriveList
	resp, err := c.c.Get("/drives", client.Config{Ctx: ctx})
	if err != nil {
		return list, err
	}
	err = checkResponse(resp, fiber.StatusOK, &list)
	return list, err
}

// CreateDrive는 현재 사용자의 드라이브를 생성합니다.
func (c *Client) CreateDrive(ctx context.Context, name, driver string) (DriveInfo, error) {
	var drive DriveInfo
	cfg, err := createJSONConfig(ctx, struct {
		Name   string `json:"name"`
		Driver string `json:"driver"`
	}{Name: name, Driver: driver})
	if err != nil {
		return drive, err
	}
	resp, err := c.c.Post("/drives", cfg)
	if err != nil {
		return drive, err
	}
	err = checkResponse(resp, fiber.StatusCreated, &drive)
	return drive, err
}

// RenameDrive는 현재 사용자가 소유한 드라이브 이름을 변경합니다.
func (c *Client) RenameDrive(ctx context.Context, id uuid.UUID, name string) (DriveInfo, error) {
	var drive DriveInfo
	cfg, err := createJSONConfig(ctx, struct {
		Name string `json:"name"`
	}{Name: name})
	if err != nil {
		return drive, err
	}
	resp, err := c.c.Patch("/drives/"+id.String(), cfg)
	if err != nil {
		return drive, err
	}
	err = checkResponse(resp, fiber.StatusOK, &drive)
	return drive, err
}

// DeleteDrive는 현재 사용자가 소유한 드라이브와 파일을 삭제합니다.
func (c *Client) DeleteDrive(ctx context.Context, id uuid.UUID) error {
	resp, err := c.c.Delete("/drives/"+id.String(), client.Config{Ctx: ctx})
	if err != nil {
		return err
	}
	return checkResponse[any](resp, fiber.StatusNoContent, nil)
}
