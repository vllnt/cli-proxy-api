package management

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/usagestats"
)

// Display names for client keys are set, read and cleared through the v8 config path API, keyed by
// the usage-stats key id, so a name never needs or stores the key value.
func TestConfigV8APIKeyNamesSetGetClear(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const credential = "fixture-credential-names"
	id := usagestats.HashedKeyID(credential)
	path := filepath.Join(t.TempDir(), "config.yaml")
	raw := "config-version: 8\nserver: {port: 8317}\naccess:\n  api-keys: [" + credential + "]\n  api-key-labels: {team-a: " + credential + "}\n"
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	h := &Handler{cfg: cfg, configFilePath: path}
	router := gin.New()
	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		router.Handle(method, "/v8/management/config/*path", h.ConfigV8)
	}
	do := func(method, url, body string, want int) *httptest.ResponseRecorder {
		t.Helper()
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(method, url, strings.NewReader(body)))
		if rec.Code != want {
			t.Fatalf("%s %s status=%d want %d body=%s", method, url, rec.Code, want, rec.Body.String())
		}
		return rec
	}
	const names = "/v8/management/config/access/api-key-names"

	do(http.MethodPatch, names, `{"`+id+`":"build box"}`, http.StatusOK)
	rec := do(http.MethodGet, names, "", http.StatusOK)
	var got map[string]string
	if err = json.Unmarshal(rec.Body.Bytes(), &got); err != nil || got[id] != "build box" || len(got) != 1 {
		t.Fatalf("GET names = %s (err %v)", rec.Body.String(), err)
	}
	if h.cfg.APIKeyNames[id] != "build box" {
		t.Fatalf("runtime config names = %v", h.cfg.APIKeyNames)
	}
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(saved), credential) != 2 {
		t.Fatalf("the key value must appear only in api-keys and api-key-labels:\n%s", saved)
	}
	loaded, err := config.LoadConfig(path)
	if err != nil || loaded.APIKeyNames[id] != "build box" || loaded.APIKeyLabels["team-a"] != credential {
		t.Fatalf("reload: names=%v labels kept=%v err=%v", loaded.APIKeyNames, loaded.APIKeyLabels["team-a"] == credential, err)
	}

	// Rename in place, then reject invalid ids and names without touching the file.
	do(http.MethodPatch, names, `{"`+id+`":"renamed box"}`, http.StatusOK)
	before, _ := os.ReadFile(path)
	do(http.MethodPatch, names, `{"`+credential+`":"raw key as id"}`, http.StatusUnprocessableEntity)
	do(http.MethodPatch, names, `{"`+id+`":"   "}`, http.StatusUnprocessableEntity)
	if after, _ := os.ReadFile(path); string(after) != string(before) {
		t.Fatal("a rejected write changed the file")
	}

	do(http.MethodDelete, names+"/"+id, "", http.StatusOK)
	loaded, err = config.LoadConfig(path)
	if err != nil || len(loaded.APIKeyNames) != 0 || len(loaded.APIKeyLabels) != 1 {
		t.Fatalf("after clear: names=%v labels=%d err=%v", loaded.APIKeyNames, len(loaded.APIKeyLabels), err)
	}
}
