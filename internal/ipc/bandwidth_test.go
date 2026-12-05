package ipc

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/catgirl-systems/oto/internal/config"
	"github.com/catgirl-systems/oto/internal/daemon"
)

func TestBandwidthConfigIPC(t *testing.T) {
	cfg := config.Default()
	cfg.Soulseek.Username, cfg.Soulseek.Password = "u", "secret"
	cfg.Soulseek.ConnectOnStartup = false
	cfg.DownloadDir = t.TempDir()
	svc, err := daemon.New(cfg, filepath.Join(t.TempDir(), "state.sqlite3"))
	must(t, err)
	defer svc.Close()
	path := filepath.Join(t.TempDir(), "config.json")
	svc.SetConfigPath(path)
	handler := NewServer(svc, "").handler()
	cfg.Bandwidth.Profiles[0].UploadSpeedLimitKiB = 17
	cfg.Bandwidth.Profiles[0].DownloadSpeedLimitKiB = 31
	raw, _ := json.Marshal(cfg)
	request := func(method string, raw []byte, status int) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(method, "/v1/config", bytes.NewReader(raw)))
		failIfFmt(t, w.Code != status, "status %d, body %s", w.Code, w.Body.String())
		return w
	}
	w := request(http.MethodPut, raw, 200)
	var safe config.SafeConfig
	must(t, json.Unmarshal(w.Body.Bytes(), &safe))
	failIf(t, safe.Bandwidth.ActiveProfileLimits() != cfg.Bandwidth.ActiveProfileLimits() || strings.Contains(w.Body.String(), "secret"), "canonical response lost limits or leaked password")
	failIf(t, svc.Snapshot().Presence != daemon.PresenceOffline, "bandwidth save connected offline service")
	loaded, err := config.Load(path)
	failIfFmt(t, err != nil || loaded.Bandwidth.ActiveProfileLimits() != safe.Bandwidth.ActiveProfileLimits(), "offline save persistence: %+v %v", loaded, err)
}
