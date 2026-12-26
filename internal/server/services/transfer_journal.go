package services

import (
	"errors"
	"time"
	"uuid"

	badgerdb "github.com/dgraph-io/badger/v4"
	"github.com/goccy/go-json"
	vfs "github.com/shabatoily/govfs"
)

const transferJournalPrefix = "drive-transfer:"

type transferJournalState string

const (
	transferCopying   transferJournalState = "copying"
	transferReady     transferJournalState = "ready"
	transferPublished transferJournalState = "published"
	transferAttention transferJournalState = "needs-attention"
)

type transferEntry struct {
	Meta         vfs.Meta `json:"meta"`
	RelativePath string   `json:"relativePath"`
	SHA256       []byte   `json:"sha256,omitempty"`
}

type transferJournalRecord struct {
	ID              uuid.UUID            `json:"id"`
	OwnerID         uuid.UUID            `json:"ownerId"`
	SourceDriveID   uuid.UUID            `json:"sourceDriveId"`
	DestinationID   uuid.UUID            `json:"destinationDriveId"`
	SourceID        uuid.UUID            `json:"sourceId"`
	SourcePath      string               `json:"sourcePath"`
	DestinationPath string               `json:"destinationPath"`
	StagePath       string               `json:"stagePath"`
	StageID         uuid.UUID            `json:"stageId"`
	Move            bool                 `json:"move"`
	State           transferJournalState `json:"state"`
	ManifestHash    []byte               `json:"manifestHash"`
	CreatedAt       time.Time            `json:"createdAt"`
	UpdatedAt       time.Time            `json:"updatedAt"`
}

type driveTransferJournal struct {
	db *badgerdb.DB
}

func newDriveTransferJournal(db *badgerdb.DB) *driveTransferJournal {
	return &driveTransferJournal{db: db}
}

func transferJournalKey(id uuid.UUID) []byte {
	return []byte(transferJournalPrefix + id.String())
}

func normalizeTransferRecord(record transferJournalRecord) transferJournalRecord {
	if record.CreatedAt.IsZero() {
		if record.UpdatedAt.IsZero() {
			record.UpdatedAt = time.Now().UTC()
		}
		record.CreatedAt = record.UpdatedAt
	}
	if record.UpdatedAt.IsZero() {
		record.UpdatedAt = record.CreatedAt
	}
	return record
}

func (j *driveTransferJournal) Create(record transferJournalRecord) (transferJournalRecord, error) {
	now := time.Now().UTC()
	record.CreatedAt = now
	record.UpdatedAt = now
	data, err := json.Marshal(record)
	if err != nil {
		return record, err
	}
	err = j.db.Update(func(tx *badgerdb.Txn) error {
		if _, err := tx.Get(transferJournalKey(record.ID)); err == nil {
			return ErrAlreadyExists
		} else if !errors.Is(err, badgerdb.ErrKeyNotFound) {
			return err
		}
		return tx.Set(transferJournalKey(record.ID), data)
	})
	return normalizeTransferRecord(record), err
}

func (j *driveTransferJournal) Save(record transferJournalRecord) error {
	record = normalizeTransferRecord(record)
	record.UpdatedAt = time.Now().UTC()
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	return j.db.Update(func(tx *badgerdb.Txn) error {
		if _, err := tx.Get(transferJournalKey(record.ID)); err != nil {
			return err
		}
		return tx.Set(transferJournalKey(record.ID), data)
	})
}

func (j *driveTransferJournal) Get(id uuid.UUID) (transferJournalRecord, error) {
	var record transferJournalRecord
	err := j.db.View(func(tx *badgerdb.Txn) error {
		item, err := tx.Get(transferJournalKey(id))
		if err != nil {
			if errors.Is(err, badgerdb.ErrKeyNotFound) {
				return ErrNotFound
			}
			return err
		}
		return item.Value(func(value []byte) error { return json.Unmarshal(value, &record) })
	})
	return normalizeTransferRecord(record), err
}

func (j *driveTransferJournal) Delete(id uuid.UUID) error {
	return j.db.Update(func(tx *badgerdb.Txn) error { return tx.Delete(transferJournalKey(id)) })
}

func (j *driveTransferJournal) DeleteIfState(id uuid.UUID, state transferJournalState) error {
	return j.db.Update(func(tx *badgerdb.Txn) error {
		item, err := tx.Get(transferJournalKey(id))
		if err != nil {
			if errors.Is(err, badgerdb.ErrKeyNotFound) {
				return ErrNotFound
			}
			return err
		}
		var record transferJournalRecord
		if err := item.Value(func(value []byte) error { return json.Unmarshal(value, &record) }); err != nil {
			return err
		}
		if record.State != state {
			return ErrTransferState
		}
		return tx.Delete(transferJournalKey(id))
	})
}

func (j *driveTransferJournal) Pending() ([]transferJournalRecord, error) {
	records := make([]transferJournalRecord, 0)
	err := j.db.View(func(tx *badgerdb.Txn) error {
		prefix := []byte(transferJournalPrefix)
		it := tx.NewIterator(badgerdb.DefaultIteratorOptions)
		defer it.Close()
		for it.Seek(prefix); it.ValidForPrefix(prefix); it.Next() {
			var record transferJournalRecord
			if err := it.Item().Value(func(value []byte) error { return json.Unmarshal(value, &record) }); err != nil {
				return err
			}
			records = append(records, normalizeTransferRecord(record))
		}
		return nil
	})
	return records, err
}
