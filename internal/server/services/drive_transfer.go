package services

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"path"
	"sort"
	"strings"
	"sync"
	"time"
	"uuid"

	"github.com/goccy/go-json"
	vfs "github.com/shabatoily/govfs"
)

var (
	ErrSourceChanged     = errors.New("source file changed during transfer")
	ErrTransferIntegrity = errors.New("copied file failed integrity verification")
	ErrTransferState     = errors.New("transfer is not in a resolvable state")
)

const transferStagePrefix = ".govfs-transfer-"

type FileTransfer struct {
	ID   uuid.UUID
	Path string
	Move bool
}

type FileTransferResult struct {
	TransferID    uuid.UUID `json:"transferId"`
	SourcePath    string    `json:"-"`
	Destination   vfs.Meta  `json:"destination"`
	SourceRemoved bool      `json:"sourceRemoved"`
	Warning       string    `json:"warning,omitempty"`
}

type DriveTransferStatus struct {
	ID              uuid.UUID
	OwnerID         uuid.UUID
	SourceDriveID   uuid.UUID
	DestinationID   uuid.UUID
	SourcePath      string
	DestinationPath string
	Operation       string
	State           string
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// FileSystem은 API 변경 작업을 드라이브 간 전송과 직렬화한다.
func (s DriveSelection) FileSystem() vfs.VFS {
	return &driveFileSystem{VFS: s.VFS, mutations: s.mutations, quota: s.quota}
}

type driveFileSystem struct {
	vfs.VFS
	mutations *sync.Mutex
	quota     *driveQuota
}

func (s *driveFileSystem) lockMutation() func() {
	if s.quota != nil {
		s.quota.lock.Lock()
	}
	if s.mutations != nil {
		s.mutations.Lock()
	}
	return func() {
		if s.mutations != nil {
			s.mutations.Unlock()
		}
		if s.quota != nil {
			s.quota.lock.Unlock()
		}
	}
}

func (s *driveFileSystem) Create(name string, r io.Reader) (vfs.Meta, error) {
	unlock := s.lockMutation()
	defer unlock()
	return s.createWithQuota(name, r)
}

func (s *driveFileSystem) Write(id uuid.UUID, r io.Reader) (vfs.Meta, error) {
	unlock := s.lockMutation()
	defer unlock()
	return s.writeWithQuota(id, r)
}

func (s *driveFileSystem) Mkdir(name string) (vfs.Meta, error) {
	unlock := s.lockMutation()
	defer unlock()
	return s.VFS.Mkdir(name)
}

func (s *driveFileSystem) Delete(id uuid.UUID) error {
	unlock := s.lockMutation()
	defer unlock()
	return s.VFS.Delete(id)
}

func (s *driveFileSystem) Move(id uuid.UUID, name string, replace ...uuid.UUID) (vfs.Meta, error) {
	unlock := s.lockMutation()
	defer unlock()
	return s.VFS.Move(id, name, replace...)
}

func (s *driveFileSystem) Copy(id uuid.UUID, name string, replace ...uuid.UUID) (vfs.Meta, error) {
	unlock := s.lockMutation()
	defer unlock()
	return s.copyWithQuota(id, name, replace...)
}

func (s *driveFileSystem) WriteComments(id uuid.UUID, comment string) (vfs.Meta, error) {
	unlock := s.lockMutation()
	defer unlock()
	return s.VFS.WriteComments(id, comment)
}

func (s *driveFileSystem) Load(r io.Reader, maxWrites int) error {
	unlock := s.lockMutation()
	defer unlock()
	return s.loadWithQuota(r, maxWrites)
}

type transferReader struct {
	context.Context
	io.Reader
}

func (r transferReader) Read(p []byte) (int, error) {
	if err := r.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(p)
}

// TransferFile은 두 드라이브를 UUID 순서로 잠그고 저널을 사용해 전송을 복구한다.
func (s DriveSelection) TransferFile(ctx context.Context, dst DriveSelection, req FileTransfer) (FileTransferResult, error) {
	if s.ID == dst.ID || s.owner != dst.owner || req.Path == vfs.Root || !path.IsAbs(req.Path) ||
		path.Clean(req.Path) != req.Path || strings.ContainsAny(req.Path, "\\\x00") ||
		strings.HasPrefix(path.Base(req.Path), transferStagePrefix) {
		return FileTransferResult{}, vfs.ErrInvalidPath
	}
	if s.quota != nil {
		s.quota.lock.Lock()
		defer s.quota.lock.Unlock()
	}
	first, second := s, dst
	if first.ID.String() > second.ID.String() {
		first, second = second, first
	}
	first.mutations.Lock()
	defer first.mutations.Unlock()
	second.mutations.Lock()
	defer second.mutations.Unlock()

	return s.beginTransfer(ctx, dst, req)
}

func (s DriveSelection) beginTransfer(ctx context.Context, dst DriveSelection, req FileTransfer) (FileTransferResult, error) {
	root, tree, entries, err := transferSnapshot(s.VFS, req.ID)
	if err != nil {
		return FileTransferResult{}, err
	}
	if root.Path == vfs.Root {
		return FileTransferResult{}, vfs.ErrInvalidPath
	}
	if dst.quota != nil {
		var size int64
		for _, entry := range entries {
			if !entry.Meta.IsDir {
				size += entry.Meta.Size
			}
		}
		if err := dst.quota.checkDriveAdd(size, 0); err != nil {
			return FileTransferResult{}, err
		}
		if !req.Move {
			if err := dst.quota.checkAdd(size, 0); err != nil {
				return FileTransferResult{}, err
			}
		}
	}
	if _, err := dst.VFS.StatByPath(req.Path); err == nil {
		return FileTransferResult{}, vfs.ErrAlreadyExists
	} else if !errors.Is(err, vfs.ErrNotFound) {
		return FileTransferResult{}, err
	}

	record := transferJournalRecord{
		ID: uuid.NewV4(), OwnerID: s.owner, SourceDriveID: s.ID, DestinationID: dst.ID,
		SourceID: req.ID, SourcePath: root.Path, DestinationPath: req.Path,
		StagePath: path.Join(path.Dir(req.Path), transferStagePrefix+uuid.NewV4().String()),
		Move:      req.Move, State: transferCopying,
	}
	if s.transfers != nil {
		var err error
		record, err = s.transfers.Create(record)
		if err != nil {
			return FileTransferResult{}, err
		}
	}

	record, staged, err := s.stageTransfer(ctx, dst, record, tree, entries)
	if err != nil {
		if cleanupErr := deleteByPath(dst.VFS, record.StagePath); cleanupErr == nil {
			if s.transfers != nil {
				err = errors.Join(err, s.transfers.Delete(record.ID))
			}
		} else {
			err = errors.Join(err, cleanupErr)
		}
		return FileTransferResult{TransferID: record.ID, SourcePath: record.SourcePath}, err
	}
	return s.finishTransfer(ctx, dst, record, staged)
}

func (s DriveSelection) stageTransfer(
	ctx context.Context,
	dst DriveSelection,
	record transferJournalRecord,
	tree *vfs.TreeNode,
	entries []transferEntry,
) (transferJournalRecord, vfs.Meta, error) {
	manifest := make(map[uuid.UUID]int, len(entries))
	for i := range entries {
		manifest[entries[i].Meta.ID] = i
	}
	var root vfs.Meta
	var err error
	if tree == nil {
		root, err = copyTransferFile(ctx, s.VFS, dst.VFS, record.SourceID, record.StagePath, &entries[0])
	} else {
		root, err = dst.VFS.Mkdir(record.StagePath)
		if err == nil {
			err = copyTransferComments(dst.VFS, root.ID, tree.Meta.Comments)
		}
		if err == nil {
			err = copyTransferChildren(ctx, s.VFS, dst.VFS, tree, root.Path, manifest, entries)
		}
	}
	if err != nil {
		return record, vfs.Meta{}, err
	}
	record.StageID = root.ID
	if s.transfers != nil {
		if saveErr := s.transfers.Save(record); saveErr != nil {
			return record, vfs.Meta{}, saveErr
		}
	}
	_, _, currentEntries, err := transferSnapshot(s.VFS, record.SourceID)
	if err != nil {
		return record, vfs.Meta{}, err
	}
	if !sameTransferSnapshot(entries, currentEntries) {
		return record, vfs.Meta{}, ErrSourceChanged
	}
	record.ManifestHash, err = transferManifestHash(entries)
	if err != nil {
		return record, vfs.Meta{}, err
	}
	record.State = transferReady
	if s.transfers != nil {
		if saveErr := s.transfers.Save(record); saveErr != nil {
			return record, vfs.Meta{}, saveErr
		}
	}
	return record, root, nil
}

func (s DriveSelection) finishTransfer(
	ctx context.Context,
	dst DriveSelection,
	record transferJournalRecord,
	staged vfs.Meta,
) (FileTransferResult, error) {
	result := FileTransferResult{TransferID: record.ID, SourcePath: record.SourcePath}
	if path.Clean(staged.Path) == path.Clean(record.StagePath) {
		published, err := s.publishTransfer(ctx, dst, record, staged)
		if err != nil {
			return result, err
		}
		staged = published
	}
	if path.Clean(staged.Path) != path.Clean(record.DestinationPath) {
		return result, vfs.ErrInvalidPath
	}
	if err := verifyTransferTree(ctx, dst.VFS, staged.ID, record.ManifestHash); err != nil {
		return result, err
	}
	record.State = transferPublished
	if s.transfers != nil {
		if err := s.transfers.Save(record); err != nil {
			return result, err
		}
	}
	result.Destination = staged
	if record.Move {
		return s.finishMove(ctx, record, result)
	}
	s.clearTransferJournal(record.ID, &result)
	return result, nil
}

func (s DriveSelection) publishTransfer(
	ctx context.Context,
	dst DriveSelection,
	record transferJournalRecord,
	staged vfs.Meta,
) (vfs.Meta, error) {
	if err := verifyTransferTree(ctx, dst.VFS, staged.ID, record.ManifestHash); err != nil {
		return vfs.Meta{}, err
	}
	if record.Move {
		fingerprint, err := transferFingerprint(ctx, s.VFS, record.SourceID)
		if err != nil {
			return vfs.Meta{}, err
		}
		if !bytes.Equal(record.ManifestHash, fingerprint) {
			return vfs.Meta{}, s.discardTransfer(dst, record, staged, ErrSourceChanged)
		}
	}
	if err := ctx.Err(); err != nil {
		return vfs.Meta{}, err
	}
	return dst.VFS.Move(staged.ID, record.DestinationPath, uuid.Nil())
}

func (s DriveSelection) finishMove(
	ctx context.Context,
	record transferJournalRecord,
	result FileTransferResult,
) (FileTransferResult, error) {
	fingerprint, err := transferFingerprint(ctx, s.VFS, record.SourceID)
	switch {
	case errors.Is(err, vfs.ErrNotFound):
		result.SourceRemoved = true
	case err != nil:
		result.Warning = "destination published; source removal is pending recovery"
		return result, nil
	case !bytes.Equal(record.ManifestHash, fingerprint):
		record.State = transferAttention
		if s.transfers != nil {
			_ = s.transfers.Save(record)
		}
		result.Warning = "destination published; source changed and was preserved"
		return result, nil
	case ctx.Err() != nil:
		result.Warning = "destination published; source removal is pending recovery"
		return result, nil
	case s.VFS.Delete(record.SourceID) != nil:
		result.Warning = "destination copied; source deletion could not be confirmed"
		return result, nil
	default:
		result.SourceRemoved = true
	}
	s.clearTransferJournal(record.ID, &result)
	return result, nil
}

func (s DriveSelection) discardTransfer(dst DriveSelection, record transferJournalRecord, staged vfs.Meta, cause error) error {
	if err := dst.VFS.Delete(staged.ID); err != nil {
		return errors.Join(cause, err)
	}
	if s.transfers != nil {
		return errors.Join(cause, s.transfers.Delete(record.ID))
	}
	return cause
}

func (s DriveSelection) clearTransferJournal(id uuid.UUID, result *FileTransferResult) {
	if s.transfers != nil {
		if err := s.transfers.Delete(id); err != nil {
			result.Warning = "transfer completed; journal cleanup is pending recovery"
		}
	}
}

func transferSnapshot(fs vfs.VFS, id uuid.UUID) (vfs.Meta, *vfs.TreeNode, []transferEntry, error) {
	root, err := fs.Stat(id)
	if err != nil {
		return vfs.Meta{}, nil, nil, err
	}
	if !root.IsDir {
		return root, nil, []transferEntry{{Meta: root}}, nil
	}
	tree, err := fs.Tree(root.Path)
	if err != nil {
		return vfs.Meta{}, nil, nil, err
	}
	entries := make([]transferEntry, 0)
	var visit func(*vfs.TreeNode)
	visit = func(node *vfs.TreeNode) {
		rel := strings.TrimPrefix(node.Meta.Path, strings.TrimSuffix(root.Path, "/"))
		rel = strings.TrimPrefix(rel, "/")
		entries = append(entries, transferEntry{Meta: node.Meta, RelativePath: rel})
		for _, child := range node.Children {
			visit(child)
		}
	}
	visit(tree)
	sort.Slice(entries, func(i, j int) bool { return entries[i].RelativePath < entries[j].RelativePath })
	return root, tree, entries, nil
}

func sameTransferSnapshot(before, after []transferEntry) bool {
	if len(before) != len(after) {
		return false
	}
	for i := range before {
		if before[i].RelativePath != after[i].RelativePath || before[i].Meta != after[i].Meta {
			return false
		}
	}
	return true
}

func copyTransferChildren(
	ctx context.Context,
	src, dst vfs.VFS,
	node *vfs.TreeNode,
	parent string,
	manifest map[uuid.UUID]int,
	entries []transferEntry,
) error {
	for _, child := range node.Children {
		if err := ctx.Err(); err != nil {
			return err
		}
		destination := path.Join(parent, child.Meta.Name)
		if child.Meta.IsDir {
			meta, err := dst.Mkdir(destination)
			if err != nil {
				return err
			}
			if commentErr := copyTransferComments(dst, meta.ID, child.Meta.Comments); commentErr != nil {
				return commentErr
			}
			if childErr := copyTransferChildren(ctx, src, dst, child, meta.Path, manifest, entries); childErr != nil {
				return childErr
			}
			continue
		}
		index, ok := manifest[child.Meta.ID]
		if !ok {
			return vfs.ErrNotFound
		}
		if _, err := copyTransferFile(ctx, src, dst, child.Meta.ID, destination, &entries[index]); err != nil {
			return err
		}
	}
	return nil
}

func copyTransferFile(ctx context.Context, src, dst vfs.VFS, id uuid.UUID, destination string, entry *transferEntry) (vfs.Meta, error) {
	file, err := src.Open(id)
	if err != nil {
		return vfs.Meta{}, err
	}
	hash := sha256.New()
	meta, createErr := dst.Create(destination, io.TeeReader(transferReader{ctx, file}, hash))
	if closeErr := file.Close(); createErr != nil || closeErr != nil {
		return vfs.Meta{}, errors.Join(createErr, closeErr)
	}
	if err = verifyTransfer(ctx, dst, meta, transferDigest{size: entry.Meta.Size, hash: hash.Sum(nil)}); err != nil {
		return vfs.Meta{}, errors.Join(err, dst.Delete(meta.ID))
	}
	if err = copyTransferComments(dst, meta.ID, entry.Meta.Comments); err != nil {
		return vfs.Meta{}, errors.Join(err, dst.Delete(meta.ID))
	}
	entry.SHA256 = hash.Sum(nil)
	return meta, nil
}

func copyTransferComments(dst vfs.VFS, id uuid.UUID, comment string) error {
	if comment == "" {
		return nil
	}
	_, err := dst.WriteComments(id, comment)
	return err
}

func transferFingerprint(ctx context.Context, fs vfs.VFS, id uuid.UUID) ([]byte, error) {
	_, _, entries, err := transferSnapshot(fs, id)
	if err != nil {
		return nil, err
	}
	for i := range entries {
		if entries[i].Meta.IsDir {
			continue
		}
		file, err := fs.Open(entries[i].Meta.ID)
		if err != nil {
			return nil, err
		}
		hash := sha256.New()
		n, err := io.Copy(hash, transferReader{ctx, file})
		if closeErr := errors.Join(err, file.Close()); closeErr != nil {
			return nil, closeErr
		}
		if n != entries[i].Meta.Size {
			return nil, ErrTransferIntegrity
		}
		entries[i].SHA256 = hash.Sum(nil)
	}
	return transferManifestHash(entries)
}

func transferManifestHash(entries []transferEntry) ([]byte, error) {
	sort.Slice(entries, func(i, j int) bool { return entries[i].RelativePath < entries[j].RelativePath })
	hash := sha256.New()
	for _, entry := range entries {
		value, err := json.Marshal(struct {
			Path     string `json:"path"`
			IsDir    bool   `json:"isDir"`
			Size     int64  `json:"size"`
			Comments string `json:"comments"`
			SHA256   []byte `json:"sha256,omitempty"`
		}{entry.RelativePath, entry.Meta.IsDir, entry.Meta.Size, entry.Meta.Comments, entry.SHA256})
		if err != nil {
			return nil, err
		}
		_, _ = hash.Write(value)
		_, _ = hash.Write([]byte{0})
	}
	return hash.Sum(nil), nil
}

func verifyTransferTree(ctx context.Context, fs vfs.VFS, id uuid.UUID, want []byte) error {
	got, err := transferFingerprint(ctx, fs, id)
	if err != nil {
		return err
	}
	if !bytes.Equal(got, want) {
		return ErrTransferIntegrity
	}
	return nil
}

type transferDigest struct {
	size int64
	hash []byte
}

func verifyTransfer(ctx context.Context, dst vfs.VFS, meta vfs.Meta, want transferDigest) error {
	file, err := dst.Open(meta.ID)
	if err != nil {
		return err
	}
	hash := sha256.New()
	n, err := io.Copy(hash, transferReader{ctx, file})
	if closeErr := errors.Join(err, file.Close()); closeErr != nil {
		return closeErr
	}
	if meta.Size != want.size || n != want.size || !bytes.Equal(hash.Sum(nil), want.hash) {
		return ErrTransferIntegrity
	}
	return nil
}

// RecoverTransfers는 재시작 전에 저널에 남은 전송을 이어서 완료한다.
func (m *DriveManager) RecoverTransfers(ctx context.Context) error {
	if m.transfers == nil {
		return nil
	}
	records, err := m.transfers.Pending()
	if err != nil {
		return err
	}
	var recoveryErr error
	for _, record := range records {
		err = m.RecoverTransfer(ctx, record.ID)
		if err != nil {
			recoveryErr = errors.Join(recoveryErr, err)
		}
	}
	return recoveryErr
}

// PendingTransfers는 운영자가 확인할 수 있는 미완료 전송 정보를 반환한다.
func (m *DriveManager) PendingTransfers() ([]DriveTransferStatus, error) {
	if m.transfers == nil {
		return []DriveTransferStatus{}, nil
	}
	records, err := m.transfers.Pending()
	if err != nil {
		return nil, err
	}
	statuses := make([]DriveTransferStatus, 0, len(records))
	for _, record := range records {
		operation := "copy"
		if record.Move {
			operation = "move"
		}
		statuses = append(statuses, DriveTransferStatus{
			ID: record.ID, OwnerID: record.OwnerID, SourceDriveID: record.SourceDriveID,
			DestinationID: record.DestinationID, SourcePath: record.SourcePath,
			DestinationPath: record.DestinationPath, Operation: operation, State: string(record.State),
			CreatedAt: record.CreatedAt, UpdatedAt: record.UpdatedAt,
		})
	}
	return statuses, nil
}

// RecoverTransfer는 지정된 전송을 잠금 아래 다시 검증하고 완료를 시도한다.
func (m *DriveManager) RecoverTransfer(ctx context.Context, id uuid.UUID) error {
	if m.transfers == nil {
		return ErrNotFound
	}
	record, err := m.transfers.Get(id)
	if err != nil {
		return err
	}
	source, err := m.AcquireSelected(record.OwnerID, record.SourceDriveID)
	if err != nil {
		return err
	}
	defer source.Release()
	destination, err := m.AcquireSelected(record.OwnerID, record.DestinationID)
	if err != nil {
		return err
	}
	defer destination.Release()
	first, second := source, destination
	if first.ID.String() > second.ID.String() {
		first, second = second, first
	}
	first.mutations.Lock()
	defer first.mutations.Unlock()
	second.mutations.Lock()
	defer second.mutations.Unlock()
	record, err = m.transfers.Get(id)
	if err != nil {
		return err
	}
	switch record.State {
	case transferCopying:
		if err := deleteByPath(destination.VFS, record.StagePath); err != nil {
			return err
		}
		return m.transfers.Delete(record.ID)
	case transferReady, transferPublished, transferAttention:
		staged, statErr := destination.VFS.Stat(record.StageID)
		if statErr != nil {
			return statErr
		}
		result, finishErr := source.finishTransfer(ctx, destination, record, staged)
		if finishErr != nil {
			return finishErr
		}
		if record.Move && !result.SourceRemoved && result.Warning != "" {
			return ErrSourceChanged
		}
		return nil
	default:
		return ErrTransferState
	}
}

// AcknowledgeTransfer는 needs-attention 전송의 원본과 대상을 그대로 두고 저널만 정리한다.
func (m *DriveManager) AcknowledgeTransfer(id uuid.UUID) error {
	if m.transfers == nil {
		return ErrNotFound
	}
	return m.transfers.DeleteIfState(id, transferAttention)
}

func deleteByPath(fs vfs.VFS, p string) error {
	meta, err := fs.StatByPath(p)
	if errors.Is(err, vfs.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return fs.Delete(meta.ID)
}
