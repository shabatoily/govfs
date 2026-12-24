package types

import "uuid"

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
