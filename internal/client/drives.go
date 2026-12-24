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
