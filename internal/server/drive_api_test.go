package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/shabatoily/govfs/internal/client"

	"github.com/shabatoily/govfs/internal/config"
	"github.com/shabatoily/govfs/internal/server/services"
	"github.com/shabatoily/govfs/internal/types"
	"github.com/shabatoily/govfs/pkg/drivers"
	"github.com/stretchr/testify/require"
)

func TestDriveAPI(t *testing.T) {
	root := t.TempDir()
	cfg := &config.Config{}
	cfg.Server.Auth.Admin = config.AdminConfig{Username: "admin", Password: "password"}
	cfg.Server.Auth.JWT = config.JWTConfig{Secret: "test-secret", Exp: time.Hour}
	cfg.System.Path = filepath.Join(root, "catalog")
	cfg.VFS.DefaultDriver = drivers.DriverTypeBBolt
	cfg.VFS.AllowedDrivers = []drivers.DriverType{drivers.DriverTypeBBolt, drivers.DriverTypeLocalStorage, drivers.DriverTypeBadger}
	cfg.VFS.MaxDrivesPerUser = 3
	cfg.VFS.Driver.BBolt.Path = filepath.Join(root, "bolt")
	cfg.VFS.Driver.LocalStorage.Path = filepath.Join(root, "local")
	cfg.VFS.Driver.Badger.Path = filepath.Join(root, "badger")
	cfg.SetContext(context.Background())
	require.NoError(t, Initialize(cfg))
	app, err := New(cfg)
	require.NoError(t, err)
	defer func() { require.NoError(t, app.Shutdown()) }()
	token := loginToken(t, app, "admin", "password")
	admin := token
	call := func(method, path string, body any, status int, header ...string) []byte {
		t.Helper()
		req := request(t, method, path, body, token)
		for _, id := range header {
			req.Header.Add("X-Drive-ID", id)
		}
		res, err := app.Test(req)
		require.NoError(t, err)
		defer res.Body.Close()
		data, err := io.ReadAll(res.Body)
		require.NoError(t, err)
		require.Equal(t, status, res.StatusCode, "%s %s: %s", method, path, data)
		return data
	}
	create := func(name, kind string, status int) string {
		t.Helper()
		data := call("POST", "/drives", map[string]string{"name": name, "driver": kind}, status)
		if status != http.StatusCreated {
			return ""
		}
		var d services.Drive
		require.NoError(t, json.Unmarshal(data, &d))
		require.Equal(t, kind, string(d.Driver))
		return d.ID.String()
	}
	call("POST", "/admin/users", map[string]string{"username": "member", "password": "password", "role": "user"}, 201)
	adminID := create("사진", "localstorage", 201)
	token = loginToken(t, app, "member", "password")
	call("GET", "/admin/transfers", nil, 403)
	var list struct {
		Drives         []services.Drive
		DefaultDriveID string
	}
	require.NoError(t, json.Unmarshal(call("GET", "/drives", nil, 200), &list))
	require.Len(t, list.Drives, 1)
	first := list.DefaultDriveID
	require.Equal(t, list.Drives[0].ID.String(), first)
	call("DELETE", "/drives/"+first, nil, 409)
	create(" ", "bbolt", 400)
	create("사진", "unknown", 400)
	second := create("사진", "localstorage", 201)
	create(" 사진 ", "bbolt", 409)
	third := create("작업", "badger", 201)
	create("초과", "bbolt", 409)
	path := "/drives/" + second
	call("PATCH", path, map[string]any{"name": "변경", "driver": nil}, 400)
	require.Contains(t, string(call("GET", path, nil, 200)), "사진")
	call("PATCH", path, map[string]string{"name": "작업"}, 409)
	call("PATCH", path, map[string]string{"name": "여행 기록"}, 200)
	for _, id := range []string{"", "invalid", "00000000-0000-0000-0000-000000000000"} {
		call("GET", "/vfs/", nil, 400, id)
	}
	call("GET", "/vfs/", nil, 400, first, second)
	call("GET", "/vfs/", nil, 404, adminID)
	call("POST", "/badger/rotate", nil, 501, second)
	call("POST", "/badger/rotate", map[string]string{}, 400, third)
	call("GET", "/badger/keys", nil, 404, third)
	call("GET", "/badger/stats", nil, 404, third)
	call("POST", "/vfs/?name=/private&isDir=true&wait=true", nil, 200, second)
	require.NotContains(t, string(call("GET", "/vfs/", nil, 200)), "private")
	require.Contains(t, string(call("GET", "/vfs/", nil, 200, second)), "private")
	require.JSONEq(t, `{"items":1,"size":0,"driveLimitBytes":0,"driveRemainingBytes":0,"userLimitBytes":0,"userRemainingBytes":0}`, string(call("GET", path+"/stats", nil, 200)))
	call("PATCH", path, map[string]string{"name": "변경", "driver": "badger"}, 400)
	require.Contains(t, string(call("GET", path, nil, 200)), "여행 기록")
	call("PUT", path+"/default", nil, 204)
	require.Contains(t, string(call("GET", "/vfs/", nil, 200)), "private")
	require.NotContains(t, string(call("GET", "/vfs/", nil, 200, first)), "private")
	call("DELETE", path, nil, 409)
	call("GET", "/sse/clients?driveId="+adminID, nil, 404)
	call("GET", "/sse/clients?driveId="+second, nil, 200)
	call("GET", "/sse/clients?driveId="+second, nil, 400, second)
	backup := call("POST", "/vfs/backup", nil, 200, second)
	call("DELETE", "/drives/"+third, nil, 204)
	destination := create("복원", "localstorage", 201)
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	file, err := form.CreateFormFile("file", "drive.bak")
	require.NoError(t, err)
	_, err = file.Write(backup)
	require.NoError(t, err)
	require.NoError(t, form.Close())
	req := request(t, "POST", "/vfs/restore", nil, token)
	req.Body = io.NopCloser(&body)
	req.ContentLength = int64(body.Len())
	req.Header.Set("Content-Type", form.FormDataContentType())
	req.Header.Set("X-Drive-ID", destination)
	res, err := app.Test(req)
	require.NoError(t, err)
	require.Equal(t, 200, res.StatusCode)
	require.NoError(t, res.Body.Close())
	require.Contains(t, string(call("GET", "/vfs/", nil, 200, destination)), "private")
	require.NotContains(t, string(call("GET", "/vfs/", nil, 200, first)), "private")
	call("DELETE", "/drives/"+destination, nil, 204)
	third = create("작업", "badger", 201)

	member := token
	token = admin
	var usage types.UserDriveStatusRes
	require.NoError(t, json.Unmarshal(call("GET", "/admin/users/"+list.Drives[0].UserID.String()+"/status", nil, 200), &usage))
	require.Len(t, usage.Drives, 3)
	require.Equal(t, 1, usage.Items)
	var pendingTransfers []types.DriveTransferStatusRes
	require.NoError(t, json.Unmarshal(call("GET", "/admin/transfers", nil, 200), &pendingTransfers))
	require.Empty(t, pendingTransfers)
	call("POST", "/admin/transfers/invalid/recover", nil, 400)
	call("GET", "/vfs/", nil, 404, second)
	call("POST", "/badger/rotate", nil, 404, third)
	call("GET", path, nil, 404)
	call("GET", path+"/stats", nil, 404)
	call("PATCH", path, map[string]string{"name": "other"}, 404)
	call("PUT", path+"/default", nil, 404)
	call("DELETE", path, nil, 404)
	call("PATCH", "/drives/"+adminID, map[string]string{"driver": "badger", "name": "changed"}, 400)
	token = member
	call("PUT", "/drives/"+first+"/default", nil, 204)
	call("DELETE", path, nil, 204)
	call("GET", "/vfs/", nil, 404, second)
	call("DELETE", path, nil, 404)
	require.NotEqual(t, second, create("여행 기록", "bbolt", 201))
	token = admin
	call("PATCH", "/admin/users/"+list.Drives[0].UserID.String(), map[string]bool{"disabled": true}, 200)
	var status struct{ OpenDrives int }
	require.NoError(t, json.Unmarshal(call("GET", "/admin/status", nil, 200), &status))
	require.Zero(t, status.OpenDrives)
	token = member
	call("GET", "/vfs/", nil, 401, third)
	token = ""
	call("GET", "/drives", nil, 401)
}

func TestSelectedDriveSSE(t *testing.T) {
	cfg := localConfig(t)
	cfg.Server.Auth.JWT = config.JWTConfig{Secret: "test-secret", Exp: time.Hour}
	cfg.SetContext(t.Context())
	require.NoError(t, Initialize(cfg))
	app, err := New(cfg)
	require.NoError(t, err)
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = app.Listener(listener, fiber.ListenConfig{DisableStartupMessage: true}) }()
	defer func() { require.NoError(t, app.Shutdown()) }()
	token := loginToken(t, app, "admin", "password")
	res, err := app.Test(request(t, "POST", "/drives", map[string]string{"name": "second", "driver": "localstorage"}, token))
	require.NoError(t, err)
	require.Equal(t, 201, res.StatusCode)
	var second services.Drive
	require.NoError(t, json.NewDecoder(res.Body).Decode(&second))
	require.NoError(t, res.Body.Close())

	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	address := "http://" + listener.Addr().String()
	firstClient, otherClient := client.New(address), client.New(address)
	firstClient.SetToken(token)
	otherClient.SetToken(token)
	otherClient.SetDriveID(second.ID)
	require.NoError(t, firstClient.VFS().CreateFile(ctx, "/same-id.txt", io.NopCloser(strings.NewReader("original")), true))
	firstFiles, err := firstClient.VFS().List(ctx, "/")
	require.NoError(t, err)
	require.Len(t, firstFiles, 1)
	backup, err := firstClient.VFS().Backup(ctx)
	require.NoError(t, err)
	backupData, err := io.ReadAll(backup)
	require.NoError(t, err)
	require.NoError(t, backup.Close())
	require.NoError(t, otherClient.VFS().Restore(ctx, io.NopCloser(bytes.NewReader(backupData))))
	otherFiles, err := otherClient.VFS().List(ctx, "/")
	require.NoError(t, err)
	require.Len(t, otherFiles, 1)
	require.Equal(t, firstFiles[0].ID, otherFiles[0].ID)
	sharedID := firstFiles[0].ID

	first, err := firstClient.SSE().SubscribeEvents(ctx)
	require.NoError(t, err)
	other, err := otherClient.SSE().SubscribeEvents(ctx)
	require.NoError(t, err)
	firstClient.SetClientID(first.ID)
	otherClient.SetClientID(other.ID)
	list, err := firstClient.Drives(ctx)
	require.NoError(t, err)
	res, err = app.Test(request(t, "PUT", "/drives/"+second.ID.String()+"/default", nil, token))
	require.NoError(t, err)
	require.Equal(t, 204, res.StatusCode)
	require.NoError(t, res.Body.Close())
	require.NoError(t, otherClient.SSE().Publish(ctx, first.ID, map[string]any{"path": "/wrong", "action": "vfs.create"}))
	require.NoError(t, firstClient.VFS().CreateDir(ctx, "/first"))
	require.NoError(t, otherClient.VFS().CreateDir(ctx, "/other"))
	for _, pair := range []struct {
		sub  *client.SSESubscription
		path string
	}{{first, "/first/"}, {other, "/other/"}} {
		select {
		case event := <-pair.sub.Events:
			require.Equal(t, pair.path, event.Data.Meta.Path)
		case <-ctx.Done():
			t.Fatal("선택한 드라이브의 이벤트가 도착하지 않았습니다")
		}
	}
	require.NoError(t, firstClient.VFS().WriteComments(ctx, sharedID, "first drive only"))
	select {
	case event := <-first.Events:
		require.Equal(t, sharedID, event.Data.Meta.ID)
	case <-ctx.Done():
		t.Fatal("변경한 파일의 이벤트가 도착하지 않았습니다")
	}
	select {
	case event := <-other.Events:
		t.Fatalf("동일 파일 UUID의 다른 드라이브에서 이벤트를 받았습니다: %#v", event)
	case <-time.After(50 * time.Millisecond):
	}
	firstMeta, err := firstClient.VFS().Stat(ctx, sharedID)
	require.NoError(t, err)
	otherMeta, err := otherClient.VFS().Stat(ctx, sharedID)
	require.NoError(t, err)
	require.Equal(t, "first drive only", firstMeta.Comments)
	require.Empty(t, otherMeta.Comments)
	firstFile, _, err := firstClient.VFS().Read(ctx, sharedID)
	require.NoError(t, err)
	firstContent, err := io.ReadAll(firstFile)
	require.NoError(t, err)
	require.NoError(t, firstFile.Close())
	otherFile, _, err := otherClient.VFS().Read(ctx, sharedID)
	require.NoError(t, err)
	otherContent, err := io.ReadAll(otherFile)
	require.NoError(t, err)
	require.NoError(t, otherFile.Close())
	require.Equal(t, "original", string(firstContent))
	require.Equal(t, "original", string(otherContent))
	require.NotEqual(t, list.DefaultDriveID, second.ID)
	firstFiles, err = firstClient.VFS().List(ctx, "/")
	require.NoError(t, err)
	otherFiles, err = otherClient.VFS().List(ctx, "/")
	require.NoError(t, err)
	require.Len(t, firstFiles, 2)
	require.Len(t, otherFiles, 2)

	res, err = app.Test(request(t, http.MethodPost, "/admin/users", map[string]string{
		"username": "member", "password": "password", "role": "user",
	}, token))
	require.NoError(t, err)
	require.Equal(t, http.StatusCreated, res.StatusCode)
	require.NoError(t, res.Body.Close())
	memberClient := client.New(address)
	memberClient.SetToken(loginToken(t, app, "member", "password"))
	memberDrives, err := memberClient.Drives(ctx)
	require.NoError(t, err)
	memberClient.SetDriveID(memberDrives.DefaultDriveID)
	require.NoError(t, memberClient.VFS().CreateFile(ctx, "/private.txt", io.NopCloser(strings.NewReader("private")), true))
	memberFiles, err := memberClient.VFS().List(ctx, "/")
	require.NoError(t, err)
	require.Len(t, memberFiles, 1)
	firstClient.SetDriveID(memberDrives.DefaultDriveID)
	_, err = firstClient.VFS().Stat(ctx, memberFiles[0].ID)
	require.ErrorContains(t, err, "404")
	require.ErrorContains(t, firstClient.VFS().WriteComments(ctx, memberFiles[0].ID, "blocked"), "404")
	require.ErrorContains(t, firstClient.VFS().Delete(ctx, memberFiles[0].ID), "404")
	memberClient.SetDriveID(list.DefaultDriveID)
	_, err = memberClient.VFS().Stat(ctx, sharedID)
	require.ErrorContains(t, err, "404")
	require.ErrorContains(t, memberClient.VFS().WriteComments(ctx, sharedID, "blocked"), "404")
	require.ErrorContains(t, memberClient.VFS().Delete(ctx, sharedID), "404")
}
