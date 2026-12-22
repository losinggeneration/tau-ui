package main

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// tauUIConfigKeys are the settings the config file carries. Each key names
// the environment variable that holds the same setting, so a file entry and
// an exported variable mean the same thing.
var tauUIConfigKeys = []string{
	"TAU_UI_PASSWORD",
	"TAU_UI_LISTEN",
	"TAU_UI_SOCKET",
	"TAU_UI_TLS_CERT",
	"TAU_UI_TLS_KEY",
	"TAU_UI_TLS_CA",
	"TAU_UI_PROJECT_ROOT",
	"TAU_UI_SUGGEST_PROMPTS",
}

// tauUIConfigPathKeys are the settings that name a path. A relative path in
// the config file resolves against the directory that holds the file, so
// the file means the same thing wherever it is read from.
var tauUIConfigPathKeys = []string{
	"TAU_UI_SOCKET",
	"TAU_UI_TLS_CERT",
	"TAU_UI_TLS_KEY",
	"TAU_UI_TLS_CA",
	"TAU_UI_PROJECT_ROOT",
}

// config holds the settings read from the config file. An exported
// variable beats the file, so the file only fills the gaps.
var config = map[string]string{}

// configPath returns the Tau UI config file: $TAU_UI_CONFIG, else
// $XDG_CONFIG_HOME/tau-ui/config.env, else ~/.config/tau-ui/config.env.
func configPath() (string, error) {
	if path := os.Getenv("TAU_UI_CONFIG"); path != "" {
		return path, nil
	}
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve home directory: %w", err)
		}
		base = filepath.Join(home, ".config")
	}
	return filepath.Join(base, "tau-ui", "config.env"), nil
}

// configDir returns the directory that holds the config file.
func configDir() (string, error) {
	path, err := configPath()
	if err != nil {
		return "", err
	}
	return filepath.Dir(path), nil
}

// loadConfig reads the config file into the config map. A missing file is
// not an error: the settings then come from the environment alone.
func loadConfig() error {
	path, err := configPath()
	if err != nil {
		return err
	}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	if info, err := os.Stat(path); err == nil && info.Mode().Perm()&0o077 != 0 {
		log.Printf("Warning: %s holds the Tau UI password and is readable by other users. Run: chmod 600 %s", path, path)
	}
	settings := parseConfig(string(data))
	for _, key := range tauUIConfigPathKeys {
		value, ok := settings[key]
		if !ok || filepath.IsAbs(value) {
			continue
		}
		settings[key] = filepath.Join(filepath.Dir(path), value)
	}
	config = settings
	return nil
}

// parseConfig reads KEY=VALUE lines. Blank lines and lines starting with #
// or ; are ignored, and a value may be quoted to keep its spaces.
func parseConfig(data string) map[string]string {
	settings := map[string]string{}
	for _, line := range strings.Split(data, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		key, value, found := strings.Cut(line, "=")
		if !found {
			log.Printf("Warning: ignoring malformed line in the Tau UI config file: %q", line)
			continue
		}
		key = strings.TrimSpace(key)
		if !slices.Contains(tauUIConfigKeys, key) {
			continue
		}
		settings[key] = unquoteConfigValue(strings.TrimSpace(value))
	}
	return settings
}

// unquoteConfigValue removes the quotes around a value and resolves the
// backslash escapes a double quoted value may carry.
func unquoteConfigValue(value string) string {
	if len(value) < 2 {
		return value
	}
	switch value[0] {
	case '\'':
		if value[len(value)-1] == '\'' {
			return value[1 : len(value)-1]
		}
	case '"':
		if value[len(value)-1] == '"' {
			return unescapeConfigValue(value[1 : len(value)-1])
		}
	}
	return value
}

// unescapeConfigValue resolves the \" and \\ escapes of a double quoted
// value. Any other backslash stays as it is.
func unescapeConfigValue(value string) string {
	var b strings.Builder
	for i := 0; i < len(value); i++ {
		if value[i] == '\\' && i+1 < len(value) {
			switch value[i+1] {
			case '"', '\\':
				b.WriteByte(value[i+1])
				i++
				continue
			}
		}
		b.WriteByte(value[i])
	}
	return b.String()
}

// setting returns the value for the named setting: the environment
// variable first, then the config file, then the fallback.
func setting(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	if value, ok := config[key]; ok && value != "" {
		return value
	}
	return fallback
}
