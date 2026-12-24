package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/shabatoily/govfs/internal/config"
	"github.com/shabatoily/govfs/internal/server/services"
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
	call("GET", "/badger/stats", nil, 501, second)
	call("GET", "/badger/stats", nil, 200, third)
	call("POST", "/vfs/?name=/private&isDir=true&wait=true", nil, 200, second)
	require.NotContains(t, string(call("GET", "/vfs/", nil, 200)), "private")
	require.Contains(t, string(call("GET", "/vfs/", nil, 200, second)), "private")
	require.JSONEq(t, `{"items":1,"size":0}`, string(call("GET", path+"/stats", nil, 200)))
	call("PATCH", path, map[string]string{"name": "변경", "driver": "badger"}, 400)
	require.Contains(t, string(call("GET", path, nil, 200)), "여행 기록")
	call("PUT", path+"/default", nil, 204)
	require.Contains(t, string(call("GET", "/vfs/", nil, 200)), "private")
	require.NotContains(t, string(call("GET", "/vfs/", nil, 200, first)), "private")
	call("DELETE", path, nil, 409)
	member := token
	token = admin
	call("GET", "/vfs/", nil, 404, second)
	call("GET", "/badger/stats", nil, 404, third)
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
