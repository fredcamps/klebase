package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// API spec test 4b (F1, F2): a good file is read, and a mistake is an error that names the line.
func TestReadConfig(t *testing.T) {
	for _, tc := range []struct {
		name, file string
		want       config
		err        string // a part of the error; empty if the file is good
	}{
		{"both", "data_dir = /data\nlisten = [::1]:80\n", config{"/data", "[::1]:80"}, ""},
		{"default address", "data_dir=/data", config{"/data", "localhost:7070"}, ""},
		{"comments and spaces", "# node 1\r\n\n  data_dir =  /my data \t# a disk\n", config{"/my data", "localhost:7070"}, ""},
		{"= and # in a value", "data_dir = /a=b#c", config{"/a=b#c", "localhost:7070"}, ""},

		{"empty file", "", config{}, "data_dir is missing"},
		{"unknown key", "data_dir = /data\n\nlissten = localhost:1", config{}, `line 3: unknown key "lissten"`},
		{"no =", "data_dir /data", config{}, "line 1: want key = value"},
		{"no value", "data_dir = # later", config{}, "line 1: data_dir has no value"},
		{"twice", "data_dir = /a\ndata_dir = /b", config{}, "line 2: data_dir is set twice"},
	} {
		path := filepath.Join(t.TempDir(), "klebase.conf")
		if err := os.WriteFile(path, []byte(tc.file), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := readConfig(path)
		if got != tc.want || (err == nil) != (tc.err == "") || err != nil && !strings.Contains(err.Error(), tc.err) {
			t.Errorf("%s: %+v, %v; want %+v, %q", tc.name, got, err, tc.want, tc.err)
		}
	}
}
