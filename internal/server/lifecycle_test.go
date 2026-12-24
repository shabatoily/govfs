package server

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/shabatoily/govfs/internal/config"
	"github.com/shabatoily/govfs/internal/server/services"
	"github.com/shabatoily/govfs/pkg/drivers"
	"github.com/shabatoily/govfs/pkg/drivers/localstorage"
	vfsLog "github.com/shabatoily/govfs/pkg/log"
	"github.com/stretchr/testify/require"
)

func localConfig(t *testing.T) *config.Config {
	root := t.TempDir()
	cfg := &config.Config{}
	cfg.System.Path = filepath.Join(root, "catalog")
	cfg.Server.Auth.Admin = config.AdminConfig{Username: "admin", Password: "password"}
	cfg.VFS.DefaultDriver = drivers.DriverTypeLocalStorage
	cfg.VFS.AllowedDrivers = []drivers.DriverType{drivers.DriverTypeLocalStorage}
	cfg.VFS.MaxDrivesPerUser = 5
	cfg.VFS.Driver.LocalStorage = localstorage.Config{Path: filepath.Join(root, "drives")}
	return cfg
}

func TestExplicitInitialization(t *testing.T) {
	cfg := localConfig(t)
	_, err := New(cfg)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.NoDirExists(t, cfg.System.Path)
	require.NoError(t, Initialize(cfg))
	require.ErrorIs(t, Initialize(cfg), os.ErrExist)
	users, err := services.OpenUserStore(cfg.System.Path, cfg.VFS)
	require.NoError(t, err)
	require.NoError(t, users.Close())
}

func initializedStore(t *testing.T) *services.UserStore {
	cfg := localConfig(t)
	require.NoError(t, Initialize(cfg))
	users, err := services.OpenUserStore(cfg.System.Path, cfg.VFS)
	require.NoError(t, err)
	t.Cleanup(func() { _ = users.Close() })
	return users
}

func TestShutdownKeepsUserStoreOpenUntilRequestCompletes(t *testing.T) {
	users := initializedStore(t)
	logger, err := vfsLog.NewLogger(vfsLog.Config{})
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{}
	cfg.SetContext(context.Background())
	drives := services.NewDriveManager(services.DriveManagerConfig{})
	app := initServer(serverContext{Config: cfg, Users: users, Drives: drives, VFSLogger: logger})
	shutdownDone := false
	t.Cleanup(func() {
		if !shutdownDone {
			_ = app.ShutdownWithTimeout(time.Second)
		}
	})
	started, shuttingDown := make(chan struct{}), make(chan struct{})
	app.Hooks().OnPreShutdown(func() error { close(shuttingDown); return nil })
	app.Get("/inflight", func(c fiber.Ctx) error {
		close(started)
		select {
		case <-shuttingDown:
		case <-time.After(5 * time.Second):
			return c.SendStatus(http.StatusGatewayTimeout)
		}
		if _, err := users.List(); err != nil {
			return c.SendStatus(http.StatusInternalServerError)
		}
		return c.SendStatus(http.StatusOK)
	})
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listening := make(chan error, 1)
	go func() { listening <- app.Listener(listener, fiber.ListenConfig{DisableStartupMessage: true}) }()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+listener.Addr().String()+"/inflight", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	response := make(chan error, 1)
	go func() {
		client := &http.Client{Timeout: 5 * time.Second}
		res, err := client.Do(req)
		if err == nil {
			_ = res.Body.Close()
			if res.StatusCode != http.StatusOK {
				err = fiber.NewError(res.StatusCode)
			}
		}
		response <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("요청 시작 대기 시간 초과")
	}
	if err := app.ShutdownWithTimeout(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	shutdownDone = true
	if err := <-response; err != nil {
		t.Fatalf("종료 중 요청 처리: %v", err)
	}
	if err := <-listening; err != nil {
		t.Fatal(err)
	}
	if _, err := users.List(); err == nil {
		t.Fatal("종료 후 저장소가 닫혀야 합니다")
	}
}

func TestShutdownKeepsResourcesOpenUntilAsyncDriveRelease(t *testing.T) {
	users := initializedStore(t)
	logger, err := vfsLog.NewLogger(vfsLog.Config{})
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{}
	cfg.SetContext(t.Context())
	drives := services.NewDriveManager(services.DriveManagerConfig{Open: users.Drives.Open, Resolve: users.Drives.Default})
	app := initServer(serverContext{Config: cfg, Users: users, Drives: drives, VFSLogger: logger})
	admin, err := users.ByUsername("admin")
	require.NoError(t, err)
	userID := admin.ID
	_, release, err := drives.Acquire(userID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "/healthz", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	res, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	closed := make(chan error, 1)
	go func() { closed <- app.Shutdown() }()
	deadline := time.Now().Add(time.Second)
	for {
		_, done, err := drives.Acquire(userID)
		if errors.Is(err, os.ErrClosed) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		done()
		if time.Now().After(deadline) {
			t.Fatal("종료 시작 대기 시간 초과")
		}
		time.Sleep(time.Millisecond)
	}
	if _, err := users.List(); err != nil {
		t.Fatalf("비동기 작업 완료 전 사용자 저장소가 닫혔습니다: %v", err)
	}
	release()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("비동기 작업 완료 후 서버 정리 대기 시간 초과")
	}
	if _, err := users.List(); err == nil {
		t.Fatal("종료 후 사용자 저장소가 닫히지 않았습니다")
	}
}
