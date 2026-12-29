package cli

import (
	"bytes"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/shabatoily/govfs/internal/config"
	"github.com/shabatoily/govfs/internal/types"
	"github.com/stretchr/testify/require"
)

func TestDriveMutationCommands(t *testing.T) {
	const driveID = "018f0000-0000-7000-8000-000000000001"
	for _, tc := range []struct {
		args         []string
		method, path string
		body         map[string]string
		status       int
		output       string
	}{
		{
			args:   []string{"create", "내 문서", "--driver", "badger"},
			method: http.MethodPost, path: "/drives",
			body: map[string]string{"name": "내 문서", "driver": "badger"}, status: http.StatusCreated,
			output: driveID + "\n",
		},
		{
			args:   []string{"rename", driveID, "Archive"},
			method: http.MethodPatch, path: "/drives/" + driveID,
			body: map[string]string{"name": "Archive"}, status: http.StatusOK,
			output: driveID + "  Archive\n",
		},
		{
			args:   []string{"delete", driveID, "--yes"},
			method: http.MethodDelete, path: "/drives/" + driveID, status: http.StatusNoContent,
		},
	} {
		t.Run(tc.args[0], func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Header.Get("Authorization") != "Bearer test-token" {
					t.Error("missing session token")
				}
				if r.Method == http.MethodGet && r.URL.Path == "/auth/me" {
					_, _ = w.Write([]byte(`{"token":"test-token"}`))
					return
				}
				if r.Method != tc.method || r.URL.Path != tc.path {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
					return
				}
				if tc.body != nil {
					var body map[string]string
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
					}
					if !maps.Equal(body, tc.body) {
						t.Errorf("unexpected drive request: %v", body)
					}
				}
				w.WriteHeader(tc.status)
				if tc.status != http.StatusNoContent {
					_, _ = w.Write([]byte(`{"id":"` + driveID + `","name":"Archive"}`))
				}
			}))
			defer server.Close()

			root := NewRootCommand(config.AppInfo{Name: "govfs-cli"})
			require.NoError(t, root.PersistentFlags().Set("config", t.TempDir()))
			require.NoError(t, setUserConfig(root, &UserConfig{ServerURL: server.URL, TokenInfo: TokenInfo{
				TokenRes: types.TokenRes{Token: "test-token", ExpiresAt: time.Now().Add(time.Hour)},
			}}))
			var output bytes.Buffer
			root.SetOut(&output)
			root.SetArgs(append([]string{"drives"}, tc.args...))
			require.NoError(t, root.Execute())
			require.Equal(t, tc.output, output.String())
		})
	}
}

func TestDeleteDriveRequiresConfirmation(t *testing.T) {
	for _, flag := range [][]string{nil, {"--yes=false"}} {
		root := NewRootCommand(config.AppInfo{Name: "govfs-cli"})
		require.NoError(t, root.PersistentFlags().Set("config", t.TempDir()))
		root.SetArgs(append([]string{"drives", "delete", "018f0000-0000-7000-8000-000000000001"}, flag...))
		require.ErrorContains(t, root.Execute(), "pass --yes to confirm")
	}
}
