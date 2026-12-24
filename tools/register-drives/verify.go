package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/rs/zerolog"
	"github.com/shabatoily/govfs/pkg/log"

	vfs "github.com/shabatoily/govfs"
	"github.com/shabatoily/govfs/pkg/drivers"
)

func driveConfig(kind drivers.DriverType, path string) drivers.Config {
	c := drivers.Config{Type: kind}
	switch kind {
	case drivers.DriverTypeBBolt:
		c.BBolt.Path = path
	case drivers.DriverTypeBadger:
		c.Badger.Path = path
		// 표준 출력에는 UUID 대응표만 남긴다.
		c.Badger.Logger = &log.Logger{Logger: zerolog.New(os.Stderr)}
	case drivers.DriverTypeLocalStorage:
		c.LocalStorage.Path = path
	}
	return c
}

// 파일 순서와 가상 루트는 엔진별로 다르므로 경로 순으로 실제 항목만 비교한다.
func contents(drive vfs.VFS) (string, error) {
	tree, err := drive.Tree(vfs.Root)
	if err != nil {
		return "", err
	}
	var files []vfs.Meta
	for node := range tree.Walk() {
		if node.Meta.Path != vfs.Root {
			files = append(files, node.Meta)
		}
	}
	slices.SortFunc(files, func(a, b vfs.Meta) int { return strings.Compare(a.Path, b.Path) })
	h := sha256.New()
	enc := json.NewEncoder(h)
	for _, m := range files {
		byID, err := drive.Stat(m.ID)
		if err != nil {
			return "", err
		}
		if byID.Path != m.Path || byID.Size != m.Size {
			return "", fmt.Errorf("invalid file index: %s", m.ID)
		}
		if err := enc.Encode(m); err != nil {
			return "", err
		}
		if m.IsDir {
			continue
		}
		f, err := drive.Open(m.ID)
		if err != nil {
			return "", err
		}
		n, err := io.Copy(h, f)
		if err := errors.Join(err, f.Close()); err != nil {
			return "", err
		}
		if n != m.Size {
			return "", fmt.Errorf("size mismatch: %s", m.ID)
		}
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}
