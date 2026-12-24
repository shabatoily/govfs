package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/golang-jwt/jwt/v5"
	"github.com/shabatoily/govfs/internal/config"
	"github.com/shabatoily/govfs/internal/types"
	"github.com/shabatoily/govfs/pkg/drivers"
	"github.com/shabatoily/govfs/pkg/drivers/badger"
	"github.com/shabatoily/govfs/pkg/drivers/localstorage"
)

func TestNewSupportsLocalStorage(t *testing.T) {
	root := filepath.Join(t.TempDir(), "drives")
	cfg := &config.Config{
		Server: config.ServerConfig{Auth: config.AuthConfig{
			Admin: config.AdminConfig{Username: "admin", Password: "password"},
			JWT:   config.JWTConfig{Secret: "test-secret", Exp: time.Hour},
		}},
		VFS: config.VfsConfig{Driver: drivers.Config{
			Type:         drivers.DriverTypeLocalStorage,
			LocalStorage: localstorage.Config{Path: root},
		}},
	}
	cfg.System.Path = filepath.Join(t.TempDir(), "catalog")
	cfg.VFS.DefaultDriver = cfg.VFS.Driver.Type
	cfg.VFS.AllowedDrivers = []drivers.DriverType{cfg.VFS.DefaultDriver}
	cfg.VFS.MaxDrivesPerUser = 5
	cfg.SetContext(context.Background())
	if err := Initialize(cfg); err != nil {
		t.Fatal(err)
	}
	app, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Shutdown() })

	loginRes, err := app.Test(request(t, http.MethodPost, "/auth/login", types.LoginReq{Username: "admin", Password: "password"}, ""))
	if err != nil {
		t.Fatal(err)
	}
	var login types.TokenRes
	if err := json.NewDecoder(loginRes.Body).Decode(&login); err != nil {
		_ = loginRes.Body.Close()
		t.Fatal(err)
	}
	_ = loginRes.Body.Close()
	parsed, err := jwt.Parse(login.Token, func(*jwt.Token) (any, error) { return []byte(cfg.Server.Auth.JWT.Secret), nil })
	if err != nil {
		t.Fatal(err)
	}
	exp, err := parsed.Claims.GetExpirationTime()
	if err != nil || exp == nil || !login.ExpiresAt.Equal(exp.Time) {
		t.Fatalf("JWT와 로그인 응답의 만료 시각 불일치: %v, %v", login.ExpiresAt, err)
	}
	foundCookie := false
	for _, cookie := range loginRes.Cookies() {
		if cookie.Name == types.CookieAcessToken {
			foundCookie = true
			if cookie.Value != login.Token || !cookie.Expires.Equal(exp.Time) {
				t.Fatalf("JWT와 쿠키의 만료 시각 불일치: %#v", cookie)
			}
		}
	}
	if !foundCookie {
		t.Fatal("인증 쿠키가 없습니다")
	}
	token := login.Token
	meRes, err := app.Test(request(t, http.MethodGet, "/auth/me", nil, token))
	if err != nil {
		t.Fatal(err)
	}
	var me types.TokenRes
	if err := json.NewDecoder(meRes.Body).Decode(&me); err != nil {
		_ = meRes.Body.Close()
		t.Fatal(err)
	}
	_ = meRes.Body.Close()
	if meRes.StatusCode != http.StatusOK || !me.ExpiresAt.Equal(login.ExpiresAt) {
		t.Fatalf("로그인 상태 응답 = %d, %#v", meRes.StatusCode, me)
	}
	for _, claims := range []jwt.MapClaims{
		{"sub": login.ID.String()},
		{"sub": login.ID.String(), "exp": nil},
		{"sub": login.ID.String(), "exp": "invalid"},
		{"sub": login.ID.String(), "exp": time.Now().Add(-time.Hour).Unix()},
	} {
		invalidToken, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(cfg.Server.Auth.JWT.Secret))
		if err != nil {
			t.Fatal(err)
		}
		for _, route := range []string{"/auth/me", "/vfs/?q=/"} {
			res, err := app.Test(request(t, http.MethodGet, route, nil, invalidToken))
			if err != nil {
				t.Fatal(err)
			}
			_ = res.Body.Close()
			if res.StatusCode != http.StatusUnauthorized {
				t.Fatalf("만료 정보 %v, 경로 %s: 상태 = %d", claims["exp"], route, res.StatusCode)
			}
		}
	}
	res, err := app.Test(request(t, http.MethodGet, "/vfs/?q=/", nil, token))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("LocalStorage VFS 목록 상태 = %d", res.StatusCode)
	}

	logoutRes, err := app.Test(request(t, http.MethodPost, "/auth/logout", nil, token))
	if err != nil {
		t.Fatal(err)
	}
	_ = logoutRes.Body.Close()
	if logoutRes.StatusCode != http.StatusNoContent {
		t.Fatalf("로그아웃 상태 = %d", logoutRes.StatusCode)
	}
	statusRes, err := app.Test(request(t, http.MethodGet, "/admin/status", nil, token))
	if err != nil {
		t.Fatal(err)
	}
	defer statusRes.Body.Close()
	var status types.StatusRes
	if err := json.NewDecoder(statusRes.Body).Decode(&status); err != nil {
		t.Fatal(err)
	}
	if status.OpenDrives != 0 {
		t.Fatalf("로그아웃 후 열린 드라이브 = %d", status.OpenDrives)
	}
}

func TestUserSystemAdminBoundary(t *testing.T) {
	cfg := &config.Config{
		Server: config.ServerConfig{
			Middlewares: config.MiddlewareConfig{Pprof: true},
			Auth: config.AuthConfig{
				Admin: config.AdminConfig{Username: "admin", Password: "password"},
				JWT:   config.JWTConfig{Secret: "test-secret", Exp: time.Hour},
			},
		},
		VFS: config.VfsConfig{Driver: drivers.Config{
			Type:   drivers.DriverTypeBadger,
			Badger: badger.Config{Path: filepath.Join(t.TempDir(), "drives")},
		}},
	}
	cfg.System.Path = filepath.Join(t.TempDir(), "catalog")
	cfg.VFS.DefaultDriver = cfg.VFS.Driver.Type
	cfg.VFS.AllowedDrivers = []drivers.DriverType{cfg.VFS.DefaultDriver}
	cfg.VFS.MaxDrivesPerUser = 5
	cfg.SetContext(context.Background())
	if err := Initialize(cfg); err != nil {
		t.Fatal(err)
	}
	app, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Shutdown() })

	adminToken := loginToken(t, app, "admin", "password")
	createReq := request(t, http.MethodPost, "/admin/users", map[string]any{
		"username": "member", "password": "password", "role": "user",
	}, adminToken)
	createRes, err := app.Test(createReq)
	if err != nil {
		t.Fatal(err)
	}
	if createRes.StatusCode != http.StatusCreated {
		_ = createRes.Body.Close()
		t.Fatalf("사용자 생성 상태 = %d", createRes.StatusCode)
	}
	var member types.UserRes
	if err := json.NewDecoder(createRes.Body).Decode(&member); err != nil {
		_ = createRes.Body.Close()
		t.Fatal(err)
	}
	_ = createRes.Body.Close()

	memberToken := loginToken(t, app, "member", "password")
	invalidPasswordRes, err := app.Test(request(t, http.MethodPatch, "/auth/password", types.ChangePasswordReq{
		CurrentPassword: "wrong", NewPassword: "changed-password",
	}, memberToken))
	if err != nil {
		t.Fatal(err)
	}
	_ = invalidPasswordRes.Body.Close()
	if invalidPasswordRes.StatusCode != http.StatusUnauthorized {
		t.Fatalf("현재 비밀번호 불일치 상태 = %d", invalidPasswordRes.StatusCode)
	}
	passwordRes, err := app.Test(request(t, http.MethodPatch, "/auth/password", types.ChangePasswordReq{
		CurrentPassword: "password", NewPassword: "changed-password",
	}, memberToken), fiber.TestConfig{Timeout: 5 * time.Second, FailOnTimeout: true})
	if err != nil {
		t.Fatal(err)
	}
	_ = passwordRes.Body.Close()
	if passwordRes.StatusCode != http.StatusNoContent {
		t.Fatalf("비밀번호 변경 상태 = %d", passwordRes.StatusCode)
	}
	oldTokenRes, err := app.Test(request(t, http.MethodGet, "/auth/me", nil, memberToken))
	if err != nil {
		t.Fatal(err)
	}
	_ = oldTokenRes.Body.Close()
	if oldTokenRes.StatusCode != http.StatusUnauthorized {
		t.Fatalf("old token after password change = %d", oldTokenRes.StatusCode)
	}
	memberToken = loginToken(t, app, "member", "changed-password")
	for _, tc := range []struct {
		token  string
		status int
	}{{"", 401}, {memberToken, 403}, {adminToken, 200}} {
		res, err := app.Test(request(t, http.MethodGet, "/debug/pprof/", nil, tc.token))
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.StatusCode != tc.status {
			t.Fatalf("pprof status = %d, want %d", res.StatusCode, tc.status)
		}
	}
	resetRes, err := app.Test(request(t, http.MethodPatch, "/admin/users/"+member.ID.String(), map[string]string{"password": "reset-password"}, adminToken))
	if err != nil {
		t.Fatal(err)
	}
	_ = resetRes.Body.Close()
	if resetRes.StatusCode != http.StatusOK {
		t.Fatalf("password reset = %d", resetRes.StatusCode)
	}
	resetMe, err := app.Test(request(t, http.MethodGet, "/auth/me", nil, memberToken))
	if err != nil {
		t.Fatal(err)
	}
	_ = resetMe.Body.Close()
	if resetMe.StatusCode != http.StatusUnauthorized {
		t.Fatalf("old token after reset = %d", resetMe.StatusCode)
	}
	memberToken = loginToken(t, app, "member", "reset-password")

	listRes, err := app.Test(request(t, http.MethodGet, "/admin/users", nil, memberToken))
	if err != nil {
		t.Fatal(err)
	}
	_ = listRes.Body.Close()
	if listRes.StatusCode != http.StatusForbidden {
		t.Fatalf("일반 사용자 관리 API 상태 = %d", listRes.StatusCode)
	}

	disabled := true
	updateRes, err := app.Test(request(t, http.MethodPatch, "/admin/users/"+member.ID.String(), types.UpdateUserReq{Disabled: &disabled}, adminToken))
	if err != nil {
		t.Fatal(err)
	}
	_ = updateRes.Body.Close()
	if updateRes.StatusCode != http.StatusOK {
		t.Fatalf("사용자 비활성화 상태 = %d", updateRes.StatusCode)
	}
	meRes, err := app.Test(request(t, http.MethodGet, "/auth/me", nil, memberToken))
	if err != nil {
		t.Fatal(err)
	}
	_ = meRes.Body.Close()
	if meRes.StatusCode != http.StatusUnauthorized {
		t.Fatalf("비활성 사용자의 기존 JWT 상태 = %d", meRes.StatusCode)
	}
	eventsRes, err := app.Test(request(t, http.MethodGet, "/admin/events", nil, adminToken))
	if err != nil {
		t.Fatal(err)
	}
	defer eventsRes.Body.Close()
	var eventPage types.UserEventPageRes
	if err := json.NewDecoder(eventsRes.Body).Decode(&eventPage); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, event := range eventPage.Items {
		if event.Username == "admin" && event.Action == "admin.update-user" && event.Status == http.StatusOK {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("사용자 수정 이벤트가 없습니다: %#v", eventPage.Items)
	}
	statusRes, err := app.Test(request(t, http.MethodGet, "/admin/users/"+member.ID.String()+"/status", nil, adminToken))
	if err != nil {
		t.Fatal(err)
	}
	defer statusRes.Body.Close()
	var status types.UserDriveStatusRes
	if err := json.NewDecoder(statusRes.Body).Decode(&status); err != nil {
		t.Fatal(err)
	}
	if status.UserID != member.ID || status.Online || status.SSECount != 0 {
		t.Fatalf("사용자 드라이브 상태 = %#v", status)
	}
}

func loginToken(t *testing.T, app *fiber.App, username, password string) string {
	t.Helper()
	res, err := app.Test(request(t, http.MethodPost, "/auth/login", types.LoginReq{Username: username, Password: password}, ""))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("로그인 상태 = %d", res.StatusCode)
	}
	var token types.TokenRes
	if err := json.NewDecoder(res.Body).Decode(&token); err != nil {
		t.Fatal(err)
	}
	return token.Token
}

func request(t *testing.T, method, path string, body any, token string) *http.Request {
	t.Helper()
	var data []byte
	if body != nil {
		var err error
		data, err = json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
	}
	req, err := http.NewRequestWithContext(context.Background(), method, path, bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return req
}
