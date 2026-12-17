package main

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// systemConfigPath is where a server install keeps its settings; the systemd
// unit reads the same file.
const systemConfigPath = "/etc/teles3/teles3.env"

// configPath is the settings file this process uses: TELES3_CONFIG, the
// server install's file if there is one, else the user's own.
func configPath() string {
	if v := os.Getenv("TELES3_CONFIG"); v != "" {
		return v
	}
	if _, err := os.Stat(systemConfigPath); err == nil {
		return systemConfigPath
	}
	return userConfigPath()
}

func userConfigPath() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "teles3.env"
	}
	return filepath.Join(dir, "teles3", "teles3.env")
}

// envFile is a KEY=VALUE settings file. Setting a key rewrites its line in
// place, so comments and order written by hand survive.
type envFile struct {
	lines []string
}

func readEnvFile(path string) (*envFile, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	f := &envFile{}
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		f.lines = append(f.lines, sc.Text())
	}
	return f, sc.Err()
}

func parseEnvLine(line string) (key, value string, ok bool) {
	line = strings.TrimSpace(line)
	if line == "" || strings.HasPrefix(line, "#") {
		return "", "", false
	}
	key, value, ok = strings.Cut(strings.TrimPrefix(line, "export "), "=")
	if !ok {
		return "", "", false
	}
	key, value = strings.TrimSpace(key), strings.TrimSpace(value)
	if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[len(value)-1] == value[0] {
		value = value[1 : len(value)-1]
	}
	return key, value, true
}

func (f *envFile) Get(key string) string {
	for _, l := range f.lines {
		if k, v, ok := parseEnvLine(l); ok && k == key {
			return v
		}
	}
	return ""
}

// Set changes a key; an empty value removes it, so the default applies.
func (f *envFile) Set(key, value string) {
	line := key + "=" + quoteEnv(value)
	for i, l := range f.lines {
		if k, _, ok := parseEnvLine(l); ok && k == key {
			if value == "" {
				f.lines = append(f.lines[:i], f.lines[i+1:]...)
			} else {
				f.lines[i] = line
			}
			return
		}
	}
	if value != "" {
		f.lines = append(f.lines, line)
	}
}

// quoteEnv quotes values that both sh and systemd's EnvironmentFile would
// otherwise read differently.
func quoteEnv(v string) string {
	if strings.ContainsAny(v, " \t#\"'\\$`") {
		return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "$", `\$`, "`", "\\`").Replace(v) + `"`
	}
	return v
}

// Write replaces the file atomically, so a crash never leaves half a config.
func (f *envFile) Write(path string, perm os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".teles3-env-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.WriteString(strings.Join(f.lines, "\n") + "\n"); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// applyConfigFile puts the file's TELES3_* settings and TZ into the environment;
// variables already set (by systemd or the shell) win.
func applyConfigFile(path string) error {
	f, err := readEnvFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	for _, l := range f.lines {
		k, v, ok := parseEnvLine(l)
		// TZ too: dates in channel answers and status follow it.
		if !ok || (!strings.HasPrefix(k, "TELES3_") && k != "TZ") {
			continue
		}
		if _, set := os.LookupEnv(k); !set {
			if err := os.Setenv(k, v); err != nil {
				return err
			}
		}
	}
	return nil
}
