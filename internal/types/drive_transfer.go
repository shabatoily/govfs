package types

import (
	"time"
	"uuid"
)

// DriveTransferReq는 다른 드라이브로 파일을 전송할 정보를 담습니다.
type DriveTransferReq struct {
	DestinationDriveID uuid.UUID `json:"destinationDriveId"`
	DestinationPath    string    `json:"destinationPath"`
	Operation          string    `json:"operation" enums:"copy,move"`
}

// DriveTransferRes는 드라이브 간 전송 결과를 담습니다.
type DriveTransferRes struct {
	TransferID    uuid.UUID `json:"transferId"`
	Destination   MetaRes   `json:"destination"`
	SourceRemoved bool      `json:"sourceRemoved"`
	Warning       string    `json:"warning,omitempty"`
}

// DriveTransferStatusRes는 운영자가 미완료 전송을 확인하기 위한 상태를 담습니다.
type DriveTransferStatusRes struct {
	ID              uuid.UUID `json:"id"`
	OwnerID         uuid.UUID `json:"ownerId"`
	SourceDriveID   uuid.UUID `json:"sourceDriveId"`
	DestinationID   uuid.UUID `json:"destinationDriveId"`
	SourcePath      string    `json:"sourcePath"`
	DestinationPath string    `json:"destinationPath"`
	Operation       string    `json:"operation" enums:"copy,move"`
	State           string    `json:"state" enums:"copying,ready,published,needs-attention"`
	CreatedAt       time.Time `json:"createdAt"`
	UpdatedAt       time.Time `json:"updatedAt"`
}
