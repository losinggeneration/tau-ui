package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestParseConfigReadsKeyValueLines(t *testing.T) {
	settings := parseConfig(`
# a comment
; another comment

TAU_UI_PASSWORD=secret
TAU_UI_LISTEN=127.0.0.1:9000
TAU_UI_SOCKET=/run/user/1000/tau/tau.sock
unknown=ignored
`)
	if settings["TAU_UI_PASSWORD"] != "secret" {
		t.Errorf("password = %q", settings["TAU_UI_PASSWORD"])
	}
	if settings["TAU_UI_LISTEN"] != "127.0.0.1:9000" {
		t.Errorf("listen = %q", settings["TAU_UI_LISTEN"])
	}
	if _, ok := settings["unknown"]; ok {
		t.Error("an unknown key must not be read")
	}
}

func TestParseConfigKeepsQuotedValues(t *testing.T) {
	settings := parseConfig("TAU_UI_PASSWORD=\"a b c\"\nTAU_UI_LISTEN='x y'\n")
	if settings["TAU_UI_PASSWORD"] != "a b c" {
		t.Errorf("password = %q", settings["TAU_UI_PASSWORD"])
	}
	if settings["TAU_UI_LISTEN"] != "x y" {
		t.Errorf("listen = %q", settings["TAU_UI_LISTEN"])
	}
}

func TestParseConfigKeepsEqualsInValue(t *testing.T) {
	settings := parseConfig("TAU_UI_PASSWORD=a=b=c\n")
	if settings["TAU_UI_PASSWORD"] != "a=b=c" {
		t.Errorf("password = %q", settings["TAU_UI_PASSWORD"])
	}
}

func TestLoadConfigResolvesRelativePathsAgainstTheFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.env")
	if err := os.WriteFile(path, []byte("TAU_UI_PROJECT_ROOT=projects\nTAU_UI_TLS_CERT=/abs/cert.pem\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TAU_UI_CONFIG", path)
	config = map[string]string{}
	if err := loadConfig(); err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if want := filepath.Join(dir, "projects"); config["TAU_UI_PROJECT_ROOT"] != want {
		t.Errorf("project root = %q, want %q", config["TAU_UI_PROJECT_ROOT"], want)
	}
	if config["TAU_UI_TLS_CERT"] != "/abs/cert.pem" {
		t.Errorf("TLS certificate = %q, want the absolute path", config["TAU_UI_TLS_CERT"])
	}
}

func TestLoadConfigAllowsAMissingFile(t *testing.T) {
	t.Setenv("TAU_UI_CONFIG", filepath.Join(t.TempDir(), "absent.env"))
	config = map[string]string{}
	if err := loadConfig(); err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if len(config) != 0 {
		t.Errorf("config = %v, want no settings", config)
	}
}

func TestSettingPrefersTheEnvironmentOverTheFile(t *testing.T) {
	t.Setenv("TAU_UI_LISTEN", "127.0.0.1:1234")
	config = map[string]string{"TAU_UI_LISTEN": "127.0.0.1:5678"}
	if got := setting("TAU_UI_LISTEN", "127.0.0.1:8787"); got != "127.0.0.1:1234" {
		t.Errorf("setting = %q, want the environment value", got)
	}
}

func TestSettingFallsBackToTheFileThenTheDefault(t *testing.T) {
	os.Unsetenv("TAU_UI_LISTEN")
	config = map[string]string{"TAU_UI_LISTEN": "127.0.0.1:5678"}
	if got := setting("TAU_UI_LISTEN", "127.0.0.1:8787"); got != "127.0.0.1:5678" {
		t.Errorf("setting = %q, want the file value", got)
	}
	config = map[string]string{}
	if got := setting("TAU_UI_LISTEN", "127.0.0.1:8787"); got != "127.0.0.1:8787" {
		t.Errorf("setting = %q, want the default", got)
	}
}

func TestConfigPathFollowsXDG(t *testing.T) {
	t.Setenv("TAU_UI_CONFIG", "")
	t.Setenv("XDG_CONFIG_HOME", "/xdg")
	path, err := configPath()
	if err != nil {
		t.Fatalf("configPath: %v", err)
	}
	if want := "/xdg/tau-ui/config.env"; path != want {
		t.Errorf("configPath = %q, want %q", path, want)
	}
}

func TestConfigPathHonorsTheOverride(t *testing.T) {
	t.Setenv("TAU_UI_CONFIG", "/somewhere/else.env")
	path, err := configPath()
	if err != nil {
		t.Fatalf("configPath: %v", err)
	}
	if path != "/somewhere/else.env" {
		t.Errorf("configPath = %q", path)
	}
}
