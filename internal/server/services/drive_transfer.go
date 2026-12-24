package services

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"path"
	"strings"
	"sync"
	"uuid"

	vfs "github.com/shabatoily/govfs"
)

var (
	ErrSourceChanged     = errors.New("source file changed during transfer")
	ErrTransferIntegrity = errors.New("copied file failed integrity verification")
)

type FileTransfer struct {
	ID   uuid.UUID
	Path string
	Move bool
}

type FileTransferResult struct {
	SourcePath    string   `json:"-"`
	Destination   vfs.Meta `json:"destination"`
	SourceRemoved bool     `json:"sourceRemoved"`
	Warning       string   `json:"warning,omitempty"`
}

// FileSystem은 API 변경 작업을 드라이브 간 전송과 직렬화한다.
func (s DriveSelection) FileSystem() vfs.VFS {
	return &driveFileSystem{VFS: s.VFS, mutations: s.mutations}
}

type driveFileSystem struct {
	vfs.VFS
	mutations *sync.Mutex
}

func (s *driveFileSystem) Create(name string, r io.Reader) (vfs.Meta, error) {
	s.mutations.Lock()
	defer s.mutations.Unlock()
	return s.VFS.Create(name, r)
}

func (s *driveFileSystem) Write(id uuid.UUID, r io.Reader) (vfs.Meta, error) {
	s.mutations.Lock()
	defer s.mutations.Unlock()
	return s.VFS.Write(id, r)
}

func (s *driveFileSystem) Mkdir(name string) (vfs.Meta, error) {
	s.mutations.Lock()
	defer s.mutations.Unlock()
	return s.VFS.Mkdir(name)
}

func (s *driveFileSystem) Delete(id uuid.UUID) error {
	s.mutations.Lock()
	defer s.mutations.Unlock()
	return s.VFS.Delete(id)
}

func (s *driveFileSystem) Move(id uuid.UUID, name string, replace ...uuid.UUID) (vfs.Meta, error) {
	s.mutations.Lock()
	defer s.mutations.Unlock()
	return s.VFS.Move(id, name, replace...)
}

func (s *driveFileSystem) Copy(id uuid.UUID, name string, replace ...uuid.UUID) (vfs.Meta, error) {
	s.mutations.Lock()
	defer s.mutations.Unlock()
	return s.VFS.Copy(id, name, replace...)
}

func (s *driveFileSystem) WriteComments(id uuid.UUID, comment string) (vfs.Meta, error) {
	s.mutations.Lock()
	defer s.mutations.Unlock()
	return s.VFS.WriteComments(id, comment)
}

func (s *driveFileSystem) Load(r io.Reader, maxWrites int) error {
	s.mutations.Lock()
	defer s.mutations.Unlock()
	return s.VFS.Load(r, maxWrites)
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

// TransferFile은 두 드라이브를 UUID 순서로 잠가 서로 반대 방향의 전송도 안전하게 처리한다.
func (s DriveSelection) TransferFile(ctx context.Context, dst DriveSelection, req FileTransfer) (FileTransferResult, error) {
	if s.ID == dst.ID || req.Path == vfs.Root || !path.IsAbs(req.Path) ||
		path.Clean(req.Path) != req.Path || strings.ContainsAny(req.Path, "\\\x00") {
		return FileTransferResult{}, vfs.ErrInvalidPath
	}
	first, second := s, dst
	if first.ID.String() > second.ID.String() {
		first, second = second, first
	}
	first.mutations.Lock()
	defer first.mutations.Unlock()
	second.mutations.Lock()
	defer second.mutations.Unlock()

	result, err := s.copyFile(ctx, dst.VFS, req)
	if err != nil || !req.Move {
		return result, err
	}
	if err := s.VFS.Delete(req.ID); err != nil {
		result.Warning = "destination copied; source deletion could not be confirmed"
		return result, nil
	}
	result.SourceRemoved = true
	return result, nil
}

func (s DriveSelection) copyFile(ctx context.Context, dst vfs.VFS, req FileTransfer) (result FileTransferResult, err error) {
	before, err := s.VFS.Stat(req.ID)
	if err != nil {
		return result, err
	}
	result.SourcePath = before.Path
	if before.IsDir {
		return result, vfs.ErrNotSupported
	}
	if _, err := dst.StatByPath(req.Path); err == nil {
		return result, vfs.ErrAlreadyExists
	} else if !errors.Is(err, vfs.ErrNotFound) {
		return result, err
	}
	src, err := s.VFS.Open(req.ID)
	if err != nil {
		return result, err
	}
	defer src.Close()
	hash := sha256.New()
	stage := path.Join(path.Dir(req.Path), "govfs-transfer-"+uuid.NewV4().String())
	temp, err := dst.Create(stage, io.TeeReader(transferReader{ctx, src}, hash))
	if err != nil {
		return result, err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, dst.Delete(temp.ID))
		}
	}()
	if verifyErr := verifyTransfer(ctx, dst, temp, transferDigest{size: before.Size, hash: hash.Sum(nil)}); verifyErr != nil {
		return result, verifyErr
	}
	if before.Comments != "" {
		if _, err = dst.WriteComments(temp.ID, before.Comments); err != nil {
			return result, err
		}
	}
	after, err := s.VFS.Stat(req.ID)
	if err != nil {
		return result, err
	}
	if before != after {
		return result, ErrSourceChanged
	}
	if contextErr := ctx.Err(); contextErr != nil {
		return result, contextErr
	}
	result.Destination, err = dst.Move(temp.ID, req.Path, uuid.Nil())
	return result, err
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
