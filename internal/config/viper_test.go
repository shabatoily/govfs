package config

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/shabatoily/govfs/pkg/drivers"
)

func TestVFSIdleTimeout(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content string
		want    time.Duration
	}{
		{"default", "", 30 * time.Minute},
		{"zero", "[vfs]\nidleTimeout = 0\n", 30 * time.Minute},
		{"configured", "[vfs]\nidleTimeout = \"5m\"\n", 5 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			if err := os.WriteFile(path, []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadWithViper(path, AppInfo{})
			if err != nil {
				t.Fatal(err)
			}
			if cfg.VFS.IdleTimeout != tc.want {
				t.Fatalf("idle timeout = %s, want %s", cfg.VFS.IdleTimeout, tc.want)
			}
		})
	}
}

func TestBadgerCacheEnvironmentOverrideRequiresConfigKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("[vfs]\ndefaultDriver = \"badger\"\n[vfs.driver.badger]\ncacheSize = 16\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("VFS_DRIVER_BADGER_CACHESIZE", "24")
	t.Setenv("VFS_DRIVER_BADGER_BLOCKCACHESIZE", "64")
	cfg, err := LoadWithViper(path, AppInfo{})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.VFS.Driver.Badger.CacheSize != 24 || cfg.VFS.Driver.Badger.BlockCacheSize != 0 {
		t.Fatalf("unexpected cache sizes: %+v", cfg.VFS.Driver.Badger)
	}
}

func TestResolveConfigExpandsHomePaths(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	cfg := Config{}
	cfg.System.Path = "~/.govfs/system/catalog"
	cfg.Server.Logger.Path = "~/.govfs/logs/server.log"
	cfg.Server.Logger.AccessLogPath = "~/.govfs/logs/access.log"
	cfg.VFS.Logger.Path = "~/.govfs/logs/vfs.log"
	cfg.VFS.Driver.Type = drivers.DriverTypeBadger
	cfg.VFS.Driver.Badger.Path = "~/.govfs/data"
	cfg.VFS.Driver.LocalStorage.Path = "~/.govfs/local"

	if err := resolveConfig(&cfg); err != nil {
		t.Fatal(err)
	}

	wantRoot := filepath.Join(home, ".govfs")
	paths := map[string]string{
		cfg.System.Path:                  filepath.Join(wantRoot, "system", "catalog"),
		cfg.Server.Logger.Path:           filepath.Join(wantRoot, "logs", "server.log"),
		cfg.Server.Logger.AccessLogPath:  filepath.Join(wantRoot, "logs", "access.log"),
		cfg.VFS.Logger.Path:              filepath.Join(wantRoot, "logs", "vfs.log"),
		cfg.VFS.Driver.Badger.Path:       filepath.Join(wantRoot, "data"),
		cfg.VFS.Driver.LocalStorage.Path: filepath.Join(wantRoot, "local"),
	}
	for got, want := range paths {
		if got != want {
			t.Errorf("홈 경로 확장 결과 = %q, 기대값 = %q", got, want)
		}
	}
}

func TestLoadConfigWithoutExtensionInDottedDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "settings.d")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "config")
	if _, err := LoadWithViper(path, AppInfo{}); err == nil {
		t.Fatal("missing configuration should return an error")
	}
	if err := os.WriteFile(path+".toml", []byte("[server]\nport = 4321\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadWithViper(path, AppInfo{Name: "govfs", Version: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server.Port != 4321 || cfg.App.Version != "test" {
		t.Fatalf("config = %+v", cfg)
	}
}

func TestConcurrentConfigLoadsAreIndependent(t *testing.T) {
	for _, port := range []int{4321, 5432} {
		t.Run(fmt.Sprint(port), func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "config.toml")
			content := fmt.Sprintf("[server]\nport = %d\n", port)
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadWithViper(path, AppInfo{})
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Server.Port != port {
				t.Fatalf("port = %d, want %d", cfg.Server.Port, port)
			}
		})
	}
}

func TestResolveConfigRejectsInvalidLogDirectory(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(parent, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := Config{}
	cfg.Server.Logger.Path = filepath.Join(parent, "server.log")
	if err := resolveConfig(&cfg); err == nil {
		t.Fatal("log parent is a file, want error")
	}
}

func TestBBoltTuningOptions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	content := `
[vfs]
defaultDriver = "bbolt"

[vfs.driver.bbolt]
timeout = "2s"
initialMmapSize = 8388608
freelistType = "hashmap"
noFreelistSync = true
`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadWithViper(path, AppInfo{})
	if err != nil {
		t.Fatal(err)
	}
	opts := cfg.VFS.Driver.BBolt.Options()
	if opts.Timeout != 2*time.Second || opts.InitialMmapSize != 8<<20 || opts.FreelistType != "hashmap" || !opts.NoFreelistSync {
		t.Fatalf("unexpected bbolt options: %s", opts)
	}
}

func TestAuthEnvironmentOverrides(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	content := `
[server.auth.admin]
username = "${SERVER_AUTH_ADMIN_USERNAME}"
password = "${SERVER_AUTH_ADMIN_PASSWORD}"

[server.auth.jwt]
secret = "${SERVER_AUTH_JWT_SECRET}"
`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SERVER_AUTH_ADMIN_USERNAME", "config-admin")
	t.Setenv("SERVER_AUTH_ADMIN_PASSWORD", "literal-$password")
	t.Setenv("SERVER_AUTH_JWT_SECRET", "config-secret")
	cfg, err := LoadWithViper(path, AppInfo{})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server.Auth.Admin.Username != "config-admin" ||
		cfg.Server.Auth.Admin.Password != "literal-$password" ||
		cfg.Server.Auth.JWT.Secret != "config-secret" {
		t.Fatal("unexpected authentication configuration")
	}
}

func TestCatalogExampleConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	for _, key := range []string{"SERVER_AUTH_ADMIN_USERNAME", "SERVER_AUTH_ADMIN_PASSWORD", "SERVER_AUTH_JWT_SECRET", "SYSTEM_PATH", "VFS_DEFAULTDRIVER", "VFS_ALLOWEDDRIVERS", "VFS_MAXDRIVESPERUSER", "SERVER_LOGGER_PATH", "SERVER_LOGGER_ACCESSLOGPATH", "VFS_LOGGER_PATH"} {
		t.Setenv(key, "")
	}
	cfg, err := LoadWithViper(filepath.Join("..", "..", "config.toml"), AppInfo{})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.System.Path != filepath.Join(home, ".govfs", "system", "catalog") || cfg.VFS.DefaultDriver != drivers.DriverTypeBBolt || len(cfg.VFS.AllowedDrivers) != 3 || cfg.VFS.MaxDrivesPerUser != 5 {
		t.Fatal("unexpected catalog configuration")
	}
	if cfg.Server.Auth.Admin.Username != "" || cfg.Server.Auth.Admin.Password != "" || cfg.Server.Auth.JWT.Secret == "${SERVER_AUTH_JWT_SECRET}" {
		t.Fatal("unresolved credentials")
	}
}
