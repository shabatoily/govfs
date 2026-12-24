package services

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"uuid"

	"github.com/shabatoily/govfs/pkg/drivers"
	"github.com/shabatoily/govfs/pkg/drivers/badger"
	"github.com/shabatoily/govfs/pkg/drivers/localstorage"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

func TestReplacementRollback(t *testing.T) {
	_, cfg := catalogConfig(t)
	for _, kind := range cfg.AllowedDrivers {
		t.Run(string(kind), func(t *testing.T) {
			d := Drive{UserID: uuid.NewV4(), ID: uuid.NewV4(), Driver: kind}
			c, dir, err := d.storage(cfg.Driver)
			require.NoError(t, err)
			require.NoError(t, os.MkdirAll(dir, 0o700))
			blank, err := drivers.New(&c)
			require.NoError(t, err)
			require.NoError(t, blank.Close())
			require.NoError(t, os.Rename(dir, dir+".backup"))
			s := new(DriveStore)
			s.cfg = cfg
			reject := func() { t.Helper(); _, err := s.Open(d); require.Error(t, err) }
			reject()
			require.NoDirExists(t, dir)
			require.NoError(t, os.CopyFS(dir, os.DirFS(dir+".backup")))
			switch kind {
			case drivers.DriverTypeBadger:
				key := filepath.Join(dir, badger.DefaultSecretFilename)
				require.NoError(t, os.Rename(key, key+".saved"))
				reject()
				require.NoFileExists(t, key)
				wrong := bytes.Repeat([]byte{42}, badger.DefaultSecretKeySize)
				require.NoError(t, os.WriteFile(key, wrong, 0o600))
				reject()
				data, err := os.ReadFile(key)
				require.NoError(t, err)
				require.Equal(t, wrong, data)
			case drivers.DriverTypeBBolt:
				store, err := bolt.Open(c.BBolt.Path, 0o600, nil)
				require.NoError(t, err)
				require.NoError(t, store.Update(func(tx *bolt.Tx) error { return tx.DeleteBucket([]byte("index")) }))
				require.NoError(t, store.Close())
				reject()
				require.NoError(t, os.WriteFile(c.BBolt.Path, []byte("invalid"), 0o600))
				reject()
			case drivers.DriverTypeLocalStorage:
				v, err := s.Open(d)
				require.NoError(t, err)
				_, err = v.Create("/lost", bytes.NewReader([]byte{1}))
				require.NoError(t, err)
				require.NoError(t, v.Close())
				require.NoError(t, os.Rename(filepath.Join(dir, "lost"), dir+".lost"))
				reject()
				idx := filepath.Join(dir, localstorage.IndexFileName)
				require.NoError(t, os.Rename(idx, idx+".saved"))
				reject()
				require.NoFileExists(t, idx)
				require.NoError(t, os.WriteFile(idx, []byte("{"), 0o600))
				reject()
			}
			require.NoError(t, os.Rename(dir, dir+".failed"))
			require.NoError(t, os.Rename(dir+".backup", dir))
			restored, err := s.Open(d)
			require.NoError(t, err)
			require.NoError(t, restored.Close())
		})
	}
}
