package main

import (
	"errors"
	"fmt"
	"os"
	"strings"
)

// config holds the settings of klebase.conf (API spec, F1).
type config struct {
	dataDir string // must exist
	listen  string
}

// readConfig reads the config file at path. Every mistake in it is an error, because a setting
// that is silently ignored is worse than a program that does not start (API spec, F2).
func readConfig(path string) (config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return config{}, fmt.Errorf("config: %w", err)
	}
	c, err := parseConfig(string(data))
	if err != nil {
		return config{}, fmt.Errorf("config: %s: %w", path, err)
	}
	return c, nil
}

func parseConfig(text string) (config, error) {
	var c config
	settings := map[string]*string{"data_dir": &c.dataDir, "listen": &c.listen}
	n := 0
	for line := range strings.Lines(text) {
		n++
		line = strings.TrimSpace(withoutComment(line))
		if line == "" {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			return config{}, fmt.Errorf("line %d: want key = value", n)
		}
		key, value = strings.TrimSpace(key), strings.TrimSpace(value)
		setting := settings[key]
		switch {
		case setting == nil:
			return config{}, fmt.Errorf("line %d: unknown key %q", n, key)
		case value == "":
			return config{}, fmt.Errorf("line %d: %s has no value", n, key)
		case *setting != "":
			return config{}, fmt.Errorf("line %d: %s is set twice", n, key)
		}
		*setting = value
	}
	if c.dataDir == "" {
		return config{}, errors.New("data_dir is missing")
	}
	if c.listen == "" {
		c.listen = "localhost:7070"
	}
	return c, nil
}

// withoutComment cuts line at a # that starts the line or follows a space, so that a # inside a
// path stays.
func withoutComment(line string) string {
	for i, r := range line {
		if r == '#' && (i == 0 || line[i-1] == ' ' || line[i-1] == '\t') {
			return line[:i]
		}
	}
	return line
}
