package services

import (
	"archive/tar"
	"compress/gzip"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"uuid"

	badgerdb "github.com/dgraph-io/badger/v4"
	"github.com/goccy/go-json"
	"github.com/shabatoily/govfs/internal/config"
	"golang.org/x/crypto/scrypt"
)

const systemBackupVersion = 1

const systemBackupMagic = "GVFSBKP1"

const (
	backupSaltSize      = 16
	backupIVSize        = aes.BlockSize
	backupMACSize       = sha256.Size
	backupKeySize       = 64
	backupAESKeySize    = 32
	backupScryptN       = 1 << 15
	backupScryptR       = 8
	backupScryptP       = 1
	backupMaxWrites     = 16
	backupManifestLimit = 16 << 20
)

type systemBackupManifest struct {
	Version       int                `json:"version"`
	SchemaVersion string             `json:"schemaVersion"`
	CreatedAt     time.Time          `json:"createdAt"`
	Drives        []Drive            `json:"drives"`
	Files         []systemBackupFile `json:"files"`
}

type systemBackupFile struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

type backupPayload struct {
	path     string
	src      string
	root     string
	relative string
}

// CreateSystemBackup는 서버 중지 상태에서 시스템 카탈로그와 모든 드라이브를 묶어 백업한다.
func CreateSystemBackup(cfg *config.Config, destination string, password []byte) error {
	if cfg == nil || destination == "" || len(password) < 12 {
		return errors.New("configuration, backup path, and a password of at least 12 bytes are required")
	}
	users, err := OpenUserStore(cfg.System.Path, cfg.VFS)
	if err != nil {
		return fmt.Errorf("system backup requires a stopped server: %w", err)
	}
	defer users.Close()
	destination, err = resolveBackupDestination(destination)
	if err != nil {
		return err
	}
	if err := validateBackupDestination(destination, cfg); err != nil {
		return err
	}

	parent := filepath.Dir(destination)
	if err := os.MkdirAll(parent, privateDirMode); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(parent, ".govfs-backup-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	encrypted, err := os.CreateTemp(parent, ".govfs-encrypted-backup-*.tmp")
	if err != nil {
		_ = tmp.Close()
		return err
	}
	encryptedPath := encrypted.Name()
	defer os.Remove(encryptedPath)
	if err := encrypted.Close(); err != nil {
		_ = tmp.Close()
		return err
	}
	catalogPath, err := createCatalogBackup(users.db)
	if err != nil {
		_ = tmp.Close()
		return err
	}
	defer os.Remove(catalogPath)
	manifest, payloads, err := collectSystemBackup(cfg, users, catalogPath)
	if err != nil {
		_ = tmp.Close()
		return err
	}
	if err := writeSystemBackupArchive(tmp, manifest, payloads); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := errors.Join(tmp.Sync(), tmp.Close()); err != nil {
		return err
	}
	if _, err := os.Stat(destination); err == nil {
		return os.ErrExist
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := encryptSystemBackup(tmpPath, encryptedPath, password); err != nil {
		return err
	}
	if err := os.Link(encryptedPath, destination); err != nil {
		return err
	}
	return os.Remove(tmpPath)
}

func resolveBackupDestination(destination string) (string, error) {
	absolute, err := filepath.Abs(destination)
	if err != nil {
		return "", err
	}
	parent, err := resolvedRoot(filepath.Dir(absolute))
	if err != nil {
		return "", err
	}
	return filepath.Join(parent, filepath.Base(absolute)), nil
}

func validateBackupDestination(destination string, cfg *config.Config) error {
	roots := []string{cfg.System.Path, cfg.VFS.Driver.Badger.Path, cfg.VFS.Driver.BBolt.Path, cfg.VFS.Driver.LocalStorage.Path}
	for _, path := range roots {
		if path == "" {
			continue
		}
		root, err := resolvedRoot(path)
		if err != nil {
			return err
		}
		if pathsOverlap(destination, root) {
			return errors.New("backup archive must be outside system and drive storage roots")
		}
	}
	return nil
}

func createCatalogBackup(db *badgerdb.DB) (string, error) {
	// 생성 중인 저장소는 백업에 포함되지 않으므로 복구 기록만 복제하지 않는다.
	if err := db.View(func(tx *badgerdb.Txn) error {
		prefix := []byte(pendingDrivePrefix)
		it := tx.NewIterator(badgerdb.IteratorOptions{Prefix: prefix})
		defer it.Close()
		it.Seek(prefix)
		if it.ValidForPrefix(prefix) {
			return errors.New("pending drive creation: start the server to recover before backing up")
		}
		return nil
	}); err != nil {
		return "", err
	}
	file, err := os.CreateTemp("", "govfs-catalog-*.bak")
	if err != nil {
		return "", err
	}
	path := file.Name()
	if _, err := db.Backup(file, 0); err != nil {
		return path, errors.Join(err, file.Close(), os.Remove(path))
	}
	if err := errors.Join(file.Sync(), file.Close()); err != nil {
		return path, errors.Join(err, os.Remove(path))
	}
	return path, nil
}

func collectSystemBackup(cfg *config.Config, users *UserStore, catalogPath string) (systemBackupManifest, []backupPayload, error) {
	manifest := systemBackupManifest{Version: systemBackupVersion, SchemaVersion: schemaVersion, CreatedAt: time.Now().UTC()}
	payloads := []backupPayload{{path: "system/catalog.backup", src: catalogPath}}
	payloads = append(payloads, backupPayload{path: "system/.secret", src: filepath.Join(cfg.System.Path, ".secret")})
	usersList, err := users.List()
	if err != nil {
		return manifest, nil, err
	}
	for _, user := range usersList {
		drives, err := users.Drives.List(user.ID)
		if err != nil {
			return manifest, nil, err
		}
		for _, drive := range drives {
			if drive.Status != driveReady && drive.Status != driveDeleting {
				return manifest, nil, fmt.Errorf("drive %s has unsupported state %q", drive.ID, drive.Status)
			}
			manifest.Drives = append(manifest.Drives, drive)
			root := filepath.Join(driverRoot(cfg.VFS.Driver, drive.Driver), drive.UserID.String(), drive.ID.String())
			prefix := filepath.ToSlash(filepath.Join("drives", string(drive.Driver), drive.UserID.String(), drive.ID.String()))
			if err := appendBackupFiles(&payloads, root, prefix); err != nil {
				return manifest, nil, err
			}
		}
	}
	for _, payload := range payloads {
		item, err := inspectBackupFile(payload)
		if err != nil {
			return manifest, nil, err
		}
		manifest.Files = append(manifest.Files, item)
	}
	return manifest, payloads, nil
}

func inspectBackupFile(payload backupPayload) (systemBackupFile, error) {
	file, closeFile, err := openBackupPayload(payload)
	if err != nil {
		return systemBackupFile{}, err
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return systemBackupFile{}, errors.Join(err, closeFile(), fmt.Errorf("backup source is not a regular file: %s", payload.path))
	}
	hash := sha256.New()
	_, err = io.Copy(hash, file)
	err = errors.Join(err, closeFile())
	if err != nil {
		return systemBackupFile{}, err
	}
	return systemBackupFile{Path: payload.path, Size: info.Size(), SHA256: hex.EncodeToString(hash.Sum(nil))}, nil
}

func writeSystemBackupArchive(file *os.File, manifest systemBackupManifest, payloads []backupPayload) error {
	gz := gzip.NewWriter(file)
	tarWriter := tar.NewWriter(gz)
	manifestData, err := json.Marshal(manifest)
	if err == nil {
		err = writeTarFile(tarWriter, "manifest.json", manifestData, 0o600)
	}
	for _, payload := range payloads {
		if err != nil {
			break
		}
		if copyErr := writeBackupPayload(tarWriter, payload); copyErr != nil {
			err = copyErr
			break
		}
	}
	return errors.Join(err, tarWriter.Close(), gz.Close())
}

func writeBackupPayload(writer *tar.Writer, payload backupPayload) error {
	file, closeFile, err := openBackupPayload(payload)
	if err != nil {
		return err
	}
	info, err := file.Stat()
	if err == nil {
		err = writer.WriteHeader(&tar.Header{Name: payload.path, Mode: 0o600, Size: info.Size(), Typeflag: tar.TypeReg})
	}
	if err == nil {
		_, err = io.Copy(writer, file)
	}
	return errors.Join(err, closeFile())
}

func openBackupPayload(payload backupPayload) (*os.File, func() error, error) {
	if payload.root == "" {
		file, err := os.Open(payload.src)
		if err != nil {
			return nil, nil, err
		}
		return file, file.Close, nil
	}
	root, err := os.OpenRoot(payload.root)
	if err != nil {
		return nil, nil, err
	}
	info, err := root.Lstat(payload.relative)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return nil, nil, errors.Join(err, root.Close(), errors.New("backup source is not a regular file"))
	}
	file, err := root.Open(payload.relative)
	if err != nil {
		return nil, nil, errors.Join(err, root.Close())
	}
	return file, func() error { return errors.Join(file.Close(), root.Close()) }, nil
}

func pathsOverlap(first, second string) bool {
	for _, pair := range [][2]string{{first, second}, {second, first}} {
		rel, err := filepath.Rel(pair[0], pair[1])
		if err == nil && (rel == "." || filepath.IsLocal(rel)) {
			return true
		}
	}
	return false
}

func appendBackupFiles(payloads *[]backupPayload, root, prefix string) error {
	return filepath.WalkDir(root, func(filePath string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("symbolic link in drive storage: %s", filePath)
		}
		if entry.IsDir() {
			return nil
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("unsupported drive storage file: %s", filePath)
		}
		rel, err := filepath.Rel(root, filePath)
		if err != nil {
			return err
		}
		*payloads = append(*payloads, backupPayload{
			path: filepath.ToSlash(filepath.Join(prefix, rel)), root: root, relative: rel,
		})
		return nil
	})
}

func writeTarFile(writer *tar.Writer, name string, data []byte, mode int64) error {
	if err := writer.WriteHeader(&tar.Header{Name: name, Mode: mode, Size: int64(len(data)), Typeflag: tar.TypeReg}); err != nil {
		return err
	}
	_, err := writer.Write(data)
	return err
}

// RestoreSystemBackup는 검증 후 새 설정 경로에만 전체 백업을 복구한다.
func RestoreSystemBackup(cfg *config.Config, archivePath string, password []byte) error {
	if cfg == nil || archivePath == "" || len(password) < 12 {
		return errors.New("configuration, backup path, and a password of at least 12 bytes are required")
	}
	if err := validateRestoreTargets(cfg); err != nil {
		return err
	}

	stage, err := os.MkdirTemp("", "govfs-restore-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	manifest, err := extractEncryptedSystemBackup(archivePath, stage, password)
	if err != nil {
		return err
	}
	if err := validateBackupManifest(cfg, manifest); err != nil {
		return err
	}
	return restoreSystemContents(cfg, stage, manifest)
}

func validateRestoreTargets(cfg *config.Config) error {
	if err := validateCatalog(cfg.System.Path, cfg.VFS); err != nil {
		return err
	}
	targets := map[string]bool{cfg.System.Path: true}
	for _, kind := range cfg.VFS.AllowedDrivers {
		root := driverRoot(cfg.VFS.Driver, kind)
		if targets[root] {
			return errors.New("overlapping restore targets")
		}
		targets[root] = true
	}
	for target := range targets {
		if _, err := os.Lstat(target); err == nil {
			return fmt.Errorf("restore target must not exist: %s", target)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func extractEncryptedSystemBackup(archivePath, stage string, password []byte) (systemBackupManifest, error) {
	decrypted, err := os.CreateTemp("", "govfs-decrypted-backup-*.tar.gz")
	if err != nil {
		return systemBackupManifest{}, err
	}
	decryptedPath := decrypted.Name()
	if err := decrypted.Close(); err != nil {
		_ = os.Remove(decryptedPath)
		return systemBackupManifest{}, err
	}
	defer os.Remove(decryptedPath)
	if err := decryptSystemBackup(archivePath, decryptedPath, password); err != nil {
		return systemBackupManifest{}, err
	}
	return extractSystemBackup(decryptedPath, stage)
}

func validateBackupManifest(cfg *config.Config, manifest systemBackupManifest) error {
	if manifest.Version != systemBackupVersion || manifest.SchemaVersion != schemaVersion {
		return fmt.Errorf("unsupported system backup or catalog schema version: backup=%d catalog=%q", manifest.Version, manifest.SchemaVersion)
	}
	driveIDs := make(map[uuid.UUID]bool, len(manifest.Drives))
	for _, drive := range manifest.Drives {
		if driveIDs[drive.ID] || drive.ID == uuid.Nil() || drive.UserID == uuid.Nil() ||
			!slices.Contains(cfg.VFS.AllowedDrivers, drive.Driver) {
			return fmt.Errorf("backup uses disallowed driver %q", drive.Driver)
		}
		driveIDs[drive.ID] = true
	}
	return nil
}

func restoreSystemContents(cfg *config.Config, stage string, manifest systemBackupManifest) (err error) {
	created := make([]string, 0, len(cfg.VFS.AllowedDrivers)+1)
	defer func() {
		if err != nil {
			for i := len(created) - 1; i >= 0; i-- {
				err = errors.Join(err, os.RemoveAll(created[i]))
			}
		}
	}()
	if err := os.MkdirAll(filepath.Dir(cfg.System.Path), privateDirMode); err != nil {
		return err
	}
	if err := os.Mkdir(cfg.System.Path, privateDirMode); err != nil {
		return err
	}
	created = append(created, cfg.System.Path)
	secret, err := os.ReadFile(filepath.Join(stage, "system", ".secret"))
	if err != nil {
		return err
	}
	if err := writeSystemSecret(cfg.System.Path, secret); err != nil {
		return err
	}
	users, err := openCatalog(cfg.System.Path, cfg.VFS, secret)
	if err != nil {
		return err
	}
	backupFile, err := os.Open(filepath.Join(stage, "system", "catalog.backup"))
	if err == nil {
		err = users.db.Load(backupFile, backupMaxWrites)
	}
	if backupFile != nil {
		err = errors.Join(err, backupFile.Close())
	}
	err = errors.Join(err, users.Close())
	if err != nil {
		return err
	}

	for _, drive := range manifest.Drives {
		root := driverRoot(cfg.VFS.Driver, drive.Driver)
		if !slices.Contains(created, root) {
			if err := os.MkdirAll(filepath.Dir(root), privateDirMode); err != nil {
				return err
			}
			if err := os.Mkdir(root, privateDirMode); err != nil {
				return err
			}
			created = append(created, root)
		}
		source := filepath.Join(stage, "drives", string(drive.Driver), drive.UserID.String(), drive.ID.String())
		destination := filepath.Join(root, drive.UserID.String(), drive.ID.String())
		if err := copyBackupTree(source, destination); err != nil {
			return err
		}
	}
	return validateRestoredBackup(cfg, manifest)
}

func writeSystemSecret(root string, secret []byte) error {
	dir, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer dir.Close()
	file, err := dir.OpenFile(".secret", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, writeErr := file.Write(secret)
	return errors.Join(writeErr, file.Sync(), file.Close())
}

func encryptSystemBackup(source, destination string, password []byte) error {
	salt := make([]byte, backupSaltSize)
	iv := make([]byte, backupIVSize)
	if _, err := rand.Read(salt); err != nil {
		return err
	}
	if _, err := rand.Read(iv); err != nil {
		return err
	}
	key, err := scrypt.Key(password, salt, backupScryptN, backupScryptR, backupScryptP, backupKeySize)
	if err != nil {
		return err
	}
	block, err := aes.NewCipher(key[:backupAESKeySize])
	if err != nil {
		return err
	}
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer input.Close()
	output, err := os.OpenFile(destination, os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	header := append(append([]byte(systemBackupMagic), salt...), iv...)
	mac := hmac.New(sha256.New, key[backupAESKeySize:])
	_, err = output.Write(header)
	if err == nil {
		_, err = mac.Write(header)
	}
	if err == nil {
		stream := cipher.NewCTR(block, iv)
		_, err = io.Copy(cipher.StreamWriter{S: stream, W: io.MultiWriter(output, mac)}, input)
	}
	if err == nil {
		_, err = output.Write(mac.Sum(nil))
	}
	return errors.Join(err, output.Sync(), output.Close())
}

func decryptSystemBackup(source, destination string, password []byte) error {
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer input.Close()
	info, err := input.Stat()
	if err != nil {
		return err
	}
	minimum := int64(len(systemBackupMagic) + backupSaltSize + backupIVSize + backupMACSize)
	if info.Size() < minimum {
		return errors.New("invalid encrypted backup size")
	}
	header := make([]byte, len(systemBackupMagic)+backupSaltSize+backupIVSize)
	if _, err := io.ReadFull(input, header); err != nil {
		return err
	}
	if string(header[:len(systemBackupMagic)]) != systemBackupMagic {
		return errors.New("invalid encrypted backup header")
	}
	saltStart := len(systemBackupMagic)
	ivStart := saltStart + backupSaltSize
	key, err := scrypt.Key(password, header[saltStart:ivStart], backupScryptN, backupScryptR, backupScryptP, backupKeySize)
	if err != nil {
		return err
	}
	block, err := aes.NewCipher(key[:backupAESKeySize])
	if err != nil {
		return err
	}
	output, err := os.OpenFile(destination, os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	mac := hmac.New(sha256.New, key[backupAESKeySize:])
	_, _ = mac.Write(header)
	ciphertext := &io.LimitedReader{R: input, N: info.Size() - minimum}
	stream := cipher.NewCTR(block, header[ivStart:])
	ciphertextReader := io.TeeReader(ciphertext, mac)
	_, copyErr := io.Copy(output, cipher.StreamReader{S: stream, R: ciphertextReader})
	var storedMAC [backupMACSize]byte
	_, readErr := io.ReadFull(input, storedMAC[:])
	if copyErr == nil && ciphertext.N != 0 {
		copyErr = io.ErrUnexpectedEOF
	}
	if copyErr == nil && readErr == nil && subtle.ConstantTimeCompare(storedMAC[:], mac.Sum(nil)) != 1 {
		copyErr = errors.New("backup authentication failed")
	}
	if copyErr == nil {
		copyErr = readErr
	}
	return errors.Join(copyErr, output.Sync(), output.Close())
}

func extractSystemBackup(archivePath, stage string) (systemBackupManifest, error) {
	file, err := os.Open(archivePath)
	if err != nil {
		return systemBackupManifest{}, err
	}
	defer file.Close()
	gz, err := gzip.NewReader(file)
	if err != nil {
		return systemBackupManifest{}, err
	}
	defer gz.Close()
	reader := tar.NewReader(gz)
	manifest, expected, err := readBackupManifest(reader)
	if err != nil {
		return systemBackupManifest{}, err
	}
	seen := make(map[string]bool)
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return systemBackupManifest{}, err
		}
		if err := extractBackupPayload(reader, header, expected, seen, stage); err != nil {
			return systemBackupManifest{}, err
		}
	}
	if len(seen) != len(expected) {
		return systemBackupManifest{}, errors.New("backup archive is incomplete")
	}
	return manifest, nil
}

func readBackupManifest(reader *tar.Reader) (systemBackupManifest, map[string]systemBackupFile, error) {
	header, err := reader.Next()
	if err != nil || header.Name != "manifest.json" || header.Typeflag != tar.TypeReg || header.Size > backupManifestLimit {
		return systemBackupManifest{}, nil, errors.Join(err, errors.New("invalid or oversized backup manifest entry"))
	}
	data, err := io.ReadAll(io.LimitReader(reader, backupManifestLimit))
	if err != nil {
		return systemBackupManifest{}, nil, err
	}
	manifest := systemBackupManifest{}
	if err := json.Unmarshal(data, &manifest); err != nil {
		return systemBackupManifest{}, nil, err
	}
	expected := make(map[string]systemBackupFile, len(manifest.Files))
	for _, item := range manifest.Files {
		local := filepath.FromSlash(item.Path)
		if !filepath.IsLocal(local) || filepath.Clean(local) != local || item.Size < 0 {
			return systemBackupManifest{}, nil, errors.New("invalid backup file manifest")
		}
		if _, err := hex.DecodeString(item.SHA256); err != nil || len(item.SHA256) != sha256.Size*2 {
			return systemBackupManifest{}, nil, errors.New("invalid backup checksum")
		}
		if item.Path != "system/catalog.backup" && item.Path != "system/.secret" && !strings.HasPrefix(item.Path, "drives/") {
			return systemBackupManifest{}, nil, errors.New("invalid backup file path")
		}
		if _, exists := expected[item.Path]; exists {
			return systemBackupManifest{}, nil, errors.New("duplicate backup manifest path")
		}
		expected[item.Path] = item
	}
	if _, hasCatalog := expected["system/catalog.backup"]; !hasCatalog {
		return systemBackupManifest{}, nil, errors.New("backup manifest is missing the system catalog")
	}
	if _, hasSecret := expected["system/.secret"]; !hasSecret {
		return systemBackupManifest{}, nil, errors.New("backup manifest is missing the system key")
	}
	return manifest, expected, nil
}

func extractBackupPayload(
	reader *tar.Reader,
	header *tar.Header,
	expected map[string]systemBackupFile,
	seen map[string]bool,
	stage string,
) error {
	local := filepath.FromSlash(header.Name)
	if header.Typeflag != tar.TypeReg || !filepath.IsLocal(local) || filepath.Clean(local) != local || strings.Contains(header.Name, "\\") {
		return errors.New("invalid backup archive entry")
	}
	item, ok := expected[header.Name]
	if !ok || seen[header.Name] || header.Size != item.Size {
		return fmt.Errorf("unexpected backup archive entry %q", header.Name)
	}
	destination := filepath.Join(stage, local)
	if err := os.MkdirAll(filepath.Dir(destination), privateDirMode); err != nil {
		return err
	}
	out, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	hash := sha256.New()
	written, copyErr := io.CopyN(io.MultiWriter(out, hash), reader, item.Size)
	closeErr := out.Close()
	if err := errors.Join(copyErr, closeErr); err != nil {
		return err
	}
	if written != item.Size || hex.EncodeToString(hash.Sum(nil)) != item.SHA256 {
		return fmt.Errorf("backup checksum mismatch: %s", header.Name)
	}
	seen[header.Name] = true
	return nil
}

func copyBackupTree(source, destination string) error {
	if _, err := os.Stat(source); errors.Is(err, os.ErrNotExist) {
		return os.MkdirAll(destination, privateDirMode)
	} else if err != nil {
		return err
	}
	if err := os.MkdirAll(destination, privateDirMode); err != nil {
		return err
	}
	sourceRoot, err := os.OpenRoot(source)
	if err != nil {
		return err
	}
	defer sourceRoot.Close()
	destinationRoot, err := os.OpenRoot(destination)
	if err != nil {
		return err
	}
	defer destinationRoot.Close()
	return filepath.WalkDir(source, func(sourcePath string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(source, sourcePath)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		info, err := sourceRoot.Lstat(rel)
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			return errors.Join(err, errors.New("invalid drive entry in backup"))
		}
		if entry.IsDir() {
			return destinationRoot.MkdirAll(rel, privateDirMode)
		}
		if !info.Mode().IsRegular() {
			return errors.New("invalid drive file in backup")
		}
		in, err := sourceRoot.Open(rel)
		if err != nil {
			return err
		}
		out, err := destinationRoot.OpenFile(rel, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			_ = in.Close()
			return err
		}
		_, copyErr := io.Copy(out, in)
		return errors.Join(copyErr, in.Close(), out.Close())
	})
}

func validateRestoredBackup(cfg *config.Config, manifest systemBackupManifest) error {
	users, err := OpenUserStore(cfg.System.Path, cfg.VFS)
	if err != nil {
		return err
	}
	defer users.Close()
	seen := make(map[uuid.UUID]bool)
	usersList, err := users.List()
	if err != nil {
		return err
	}
	for _, user := range usersList {
		drives, err := users.Drives.List(user.ID)
		if err != nil {
			return err
		}
		for _, drive := range drives {
			seen[drive.ID] = true
			if !slices.ContainsFunc(manifest.Drives, func(expected Drive) bool {
				return expected.ID == drive.ID && expected.UserID == drive.UserID && expected.Driver == drive.Driver
			}) {
				return fmt.Errorf("restored catalog contains unexpected drive %s", drive.ID)
			}
			fs, err := users.Drives.Open(drive)
			if err != nil {
				return err
			}
			tree, treeErr := fs.Tree("/")
			if treeErr == nil {
				for node := range tree.Walk() {
					if node.Meta.IsDir {
						continue
					}
					file, openErr := fs.Open(node.Meta.ID)
					if openErr != nil {
						treeErr = openErr
						break
					}
					_, readErr := io.Copy(io.Discard, file)
					treeErr = errors.Join(treeErr, readErr, file.Close())
					if treeErr != nil {
						break
					}
				}
			}
			treeErr = errors.Join(treeErr, fs.Close())
			if treeErr != nil {
				return treeErr
			}
		}
	}
	if len(seen) != len(manifest.Drives) {
		return errors.New("restored drive count does not match backup manifest")
	}
	return nil
}
