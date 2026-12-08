package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateAPIKeyNames(t *testing.T) {
	cases := []struct {
		name    string
		names   map[string]string
		wantErr string
	}{
		{"empty", nil, ""},
		{"valid", map[string]string{"key-0a1b2c3d": "build box", "key-ffffffff": "team (a)"}, ""},
		{"stale id is accepted", map[string]string{"key-00000000": "gone"}, ""},
		{"id not a key id", map[string]string{"fixture-key": "x"}, "is not a key id"},
		{"id upper hex", map[string]string{"key-0A1B2C3D": "x"}, "is not a key id"},
		{"empty name", map[string]string{"key-0a1b2c3d": "  "}, "must not be empty"},
		{"padded name", map[string]string{"key-0a1b2c3d": " x"}, "leading or trailing whitespace"},
		{"too long", map[string]string{"key-0a1b2c3d": strings.Repeat("n", MaxAPIKeyNameLength+1)}, "longer than"},
		{"control char", map[string]string{"key-0a1b2c3d": "a\nb"}, "control characters"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := (&SDKConfig{APIKeyNames: tc.names}).ValidateAPIKeyNames()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want it to contain %q", err, tc.wantErr)
			}
			for id := range tc.names {
				if !strings.HasPrefix(id, "key-") && strings.Contains(err.Error(), id) {
					t.Fatalf("error echoes the rejected entry: %v", err)
				}
			}
		})
	}
}

func TestLoadConfigReadsAndValidatesAPIKeyNames(t *testing.T) {
	dir := t.TempDir()
	write := func(body string) string {
		t.Helper()
		path := filepath.Join(dir, "config.yaml")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	path := write("config-version: 8\naccess:\n  api-keys: [\"test-key-a\"]\n  api-key-names:\n    key-0a1b2c3d: build box\n")
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if got := cfg.APIKeyNames["key-0a1b2c3d"]; got != "build box" {
		t.Fatalf("api-key-names = %v", cfg.APIKeyNames)
	}
	path = write("config-version: 8\naccess:\n  api-keys: [\"test-key-a\"]\n  api-key-names:\n    test-key-a: leaked\n")
	if _, err = LoadConfig(path); err == nil || !strings.Contains(err.Error(), "is not a key id") {
		t.Fatalf("LoadConfig with a raw key as id: err = %v", err)
	}
}
