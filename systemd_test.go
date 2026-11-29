package main

import (
	"strings"
	"testing"
)

func TestSystemdQuoteEscapesUnitSyntax(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"/usr/bin/tau-ui", `"/usr/bin/tau-ui"`},
		{"/opt/my tau/tau-ui", `"/opt/my tau/tau-ui"`},
		{"100%/$HOME", `"100%%/$$HOME"`},
		{`a"b\c`, `"a\"b\\c"`},
		{"-leading", `"-leading"`},
		{"", `""`},
	} {
		got, err := systemdQuote(tc.in)
		if err != nil {
			t.Fatalf("systemdQuote(%q): %v", tc.in, err)
		}
		if got != tc.want {
			t.Errorf("systemdQuote(%q) = %s, want %s", tc.in, got, tc.want)
		}
	}
	for _, bad := range []string{"line\nbreak", "tab\there", "del\x7f", "\xff"} {
		if _, err := systemdQuote(bad); err == nil {
			t.Errorf("systemdQuote(%q) accepted a control character", bad)
		}
	}
}

func TestSystemdEnvironmentQuotesValues(t *testing.T) {
	got, err := systemdEnvironment("TAU_UI_CONFIG", "/home/u/my config.env")
	if err != nil {
		t.Fatalf("systemdEnvironment: %v", err)
	}
	if got != `TAU_UI_CONFIG="/home/u/my config.env"` {
		t.Errorf("systemdEnvironment = %s", got)
	}
	got, err = systemdEnvironment("TAU_UI_CONFIG", "/home/u/100%/env")
	if err != nil {
		t.Fatalf("systemdEnvironment: %v", err)
	}
	if got != `TAU_UI_CONFIG="/home/u/100%%/env"` {
		t.Errorf("systemdEnvironment = %s, want the percent doubled", got)
	}
	for _, bad := range []string{"line\nbreak", "del\x7f", "\xff"} {
		if _, err := systemdEnvironment("TAU_UI_CONFIG", bad); err == nil {
			t.Errorf("systemdEnvironment(%q) accepted a control character", bad)
		}
	}
}

func TestSystemdUserUnitPinsPaths(t *testing.T) {
	unit, err := systemdUserUnit(systemdUserUnitOptions{
		Executable: "/opt/my tau/tau-ui",
		Args:       []string{"-socket", "/run/user/1/tau/tau.sock"},
		ConfigPath: "/home/u/.config/tau-ui/config.env",
		EnvDir:     "/home/u/.config/tau-ui",
		EnvFile:    "/home/u/.config/tau-ui/config.env",
	})
	if err != nil {
		t.Fatalf("systemdUserUnit: %v", err)
	}
	want := `ExecStart="/opt/my tau/tau-ui" "-socket" "/run/user/1/tau/tau.sock"`
	if !strings.Contains(unit, want) {
		t.Errorf("unit does not pin the executable and socket:\n%s", unit)
	}
	if !strings.Contains(unit, `Environment=TAU_UI_CONFIG="/home/u/.config/tau-ui/config.env"`) {
		t.Errorf("unit does not name the config file:\n%s", unit)
	}
	for _, want := range []string{"\n[Unit]\n", "\n[Service]\n", "\n[Install]\n", "\nType=simple\n", "\nRestart=on-failure\n", "\nWantedBy=default.target\n"} {
		if !strings.Contains(unit, want) {
			t.Errorf("unit is missing %q:\n%s", want, unit)
		}
	}
}

func TestSystemdUserUnitOmitsUnsetFlags(t *testing.T) {
	unit, err := systemdUserUnit(systemdUserUnitOptions{
		Executable: "/usr/bin/tau-ui",
		ConfigPath: "/home/u/.config/tau-ui/config.env",
		EnvDir:     "/home/u/.config/tau-ui",
		EnvFile:    "/home/u/.config/tau-ui/config.env",
	})
	if err != nil {
		t.Fatalf("systemdUserUnit: %v", err)
	}
	for _, unwanted := range []string{"-socket", "-tls-cert", "-tls-key", "-tls-ca", "-listen", "-project-root"} {
		if strings.Contains(unit, unwanted) {
			t.Errorf("unit sets %q without a value:\n%s", unwanted, unit)
		}
	}
}

func TestSystemdUserUnitRejectsInjectedDirectives(t *testing.T) {
	_, err := systemdUserUnit(systemdUserUnitOptions{
		Executable: "/usr/bin/tau-ui\nExecStartPre=/bin/sh",
		ConfigPath: "/home/u/.config/tau-ui/config.env",
		EnvDir:     "/home/u/.config/tau-ui",
		EnvFile:    "/home/u/.config/tau-ui/config.env",
	})
	if err == nil {
		t.Error("a newline in the executable path must not inject a unit directive")
	}
	_, err = systemdUserUnit(systemdUserUnitOptions{
		Executable: "/usr/bin/tau-ui",
		ConfigPath: "/home/u/.config/tau-ui/config.env\nExecStartPre=/bin/sh",
		EnvDir:     "/home/u/.config/tau-ui",
		EnvFile:    "/home/u/.config/tau-ui/config.env",
	})
	if err == nil {
		t.Error("a newline in the config path must not inject a unit directive")
	}
}
