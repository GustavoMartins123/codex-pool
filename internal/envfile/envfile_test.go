package envfile

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestStartupEnvSyntax(t *testing.T) {
	data := "\ufeff# comment\r\nexport FIRST = text=more # comment\r\n" +
		"EMPTY=\r\nSINGLE='literal # value' # tail\r\nDOUBLE=\"line\\nnext\\t\\\"\\\\\"\r\n" +
		"PATH_VALUE=C:\\pool\\data\r\nHASH=value#suffix\r\nUNICODE=olá\r\n"
	got, err := Parse([]byte(data), false)
	want := []Assignment{{"FIRST", "text=more"}, {"EMPTY", ""}, {"SINGLE", "literal # value"},
		{"DOUBLE", "line\nnext\t\"\\"}, {"PATH_VALUE", `C:\pool\data`}, {"HASH", "value#suffix"}, {"UNICODE", "olá"}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("parse = %#v, %v; want %#v", got, err, want)
	}
}

func TestStartupEnvRejectsInvalidFilesWithoutValuesInErrors(t *testing.T) {
	for name, input := range map[string]string{
		"assignment": "PRIVATE_VALUE\n", "key": "1KEY=private-sentinel\n",
		"quote": "KEY='private-sentinel\n", "tail": "KEY='private-sentinel' bad\n",
		"escape": `KEY="private-sentinel\q"`, "duplicate": "KEY=private-sentinel\nKEY=other\n",
		"reference": "KEY=${private-sentinel}\n", "short reference": "KEY=$PRIVATE_VALUE\n",
		"command": "KEY=$(private-sentinel)\n", "backticks": "KEY=`private-sentinel`\n",
		"quoted reference": "KEY='${private-sentinel}'\n", "NUL": "KEY=private-sentinel\x00\n",
		"encoding": "KEY=private-sentinel\xff\n", "CR": "KEY=private-sentinel\rOTHER=1\n",
		"multiline": "KEY=\"private-sentinel\nnext\"\n", "unquoted quote": "KEY=private-sentinel'\n",
		"too large": "KEY=" + strings.Repeat("x", MaxBytes),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Parse([]byte(input), false)
			if err == nil {
				t.Fatal("invalid file accepted")
			}
			if strings.Contains(err.Error(), "private-sentinel") {
				t.Fatal("error exposes value")
			}
		})
	}
	if _, err := Parse([]byte("Key=1\nKEY=2\n"), true); err == nil {
		t.Fatal("case-insensitive duplicate accepted")
	}
	if _, err := Parse([]byte("Key=1\nKEY=2\n"), false); err != nil {
		t.Fatal(err)
	}
}

func TestStartupEnvImportPrecedenceAndRollback(t *testing.T) {
	for _, fail := range []bool{false, true} {
		state := map[string]string{"EXISTING": "process", "EMPTY": ""}
		lookup := func(key string) (string, bool) { value, ok := state[key]; return value, ok }
		set := func(key, value string) error {
			if fail && key == "SECOND" {
				return errors.New("private-sentinel")
			}
			state[key] = value
			return nil
		}
		unset := func(key string) error { delete(state, key); return nil }
		err := Import([]Assignment{{"EXISTING", "file"}, {"EMPTY", "file"}, {"FIRST", "one"}, {"SECOND", "two"}}, lookup, set, unset)
		want := map[string]string{"EXISTING": "process", "EMPTY": ""}
		if !fail {
			want["FIRST"], want["SECOND"] = "one", "two"
		}
		if !reflect.DeepEqual(state, want) || (err != nil) != fail {
			t.Fatalf("import failed=%v: state=%v error=%v", fail, state, err)
		}
		if err != nil && strings.Contains(err.Error(), "private-sentinel") {
			t.Fatal("import error exposes value")
		}
	}
}

func TestStartupEnvLoadIsAtomic(t *testing.T) {
	key := "CODEX_POOL_STARTUP_ENV_ATOMIC_TEST"
	os.Unsetenv(key)
	t.Cleanup(func() { os.Unsetenv(key) })
	path := filepath.Join(t.TempDir(), "invalid.env")
	if err := os.WriteFile(path, []byte(key+"=private-sentinel\nBROKEN\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := Load(path); err == nil {
		t.Fatal("malformed file accepted")
	}
	if _, ok := os.LookupEnv(key); ok {
		t.Fatal("malformed file partially imported")
	}
	if err := Load(filepath.Dir(path)); err == nil {
		t.Fatal("directory accepted as env file")
	}
	if err := Load(path + ".missing"); err == nil {
		t.Fatal("missing file accepted")
	}
}
