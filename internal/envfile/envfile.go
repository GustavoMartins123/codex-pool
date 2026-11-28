// Package envfile loads a dotenv-style startup file into the process
// environment without overriding variables the process already has.
package envfile

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"unicode/utf8"
)

const MaxBytes = 1 << 20

type Assignment struct {
	Key, Value string
}

func Load(path string) error {
	if path == "" {
		return nil
	}
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("environment file %q: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("environment file %q: must be a regular file", path)
	}
	file, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("environment file %q: %w", path, err)
	}
	defer file.Close()
	info, err = file.Stat()
	if err != nil {
		return fmt.Errorf("environment file %q: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("environment file %q: must be a regular file", path)
	}
	data, err := io.ReadAll(io.LimitReader(file, MaxBytes+1))
	if err != nil {
		return fmt.Errorf("environment file %q: %w", path, err)
	}
	entries, err := Parse(data, runtime.GOOS == "windows")
	if err != nil {
		return fmt.Errorf("environment file %q: %w", path, err)
	}
	if err := Import(entries, os.LookupEnv, os.Setenv, os.Unsetenv); err != nil {
		return fmt.Errorf("environment file %q: %w", path, err)
	}
	return nil
}

func Parse(data []byte, foldKeys bool) ([]Assignment, error) {
	if len(data) > MaxBytes {
		return nil, errors.New("exceeds 1 MiB limit")
	}
	if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return nil, errors.New("must be UTF-8 without NUL bytes")
	}
	data = bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf})
	seen := make(map[string]bool)
	var entries []Assignment
	for index, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSuffix(line, "\r")
		line = strings.Trim(line, " \t")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fail := func(reason string) ([]Assignment, error) {
			return nil, fmt.Errorf("line %d: %s", index+1, reason)
		}
		if strings.ContainsRune(line, '\r') {
			return fail("unexpected carriage return")
		}
		if strings.HasPrefix(line, "export ") || strings.HasPrefix(line, "export\t") {
			line = strings.TrimLeft(line[6:], " \t")
		}
		key, raw, ok := strings.Cut(line, "=")
		key = strings.Trim(key, " \t")
		if !ok || !validKey(key) {
			return fail("invalid assignment or variable name")
		}
		identity := key
		if foldKeys {
			identity = strings.ToUpper(key)
		}
		if seen[identity] {
			return fail("duplicate variable")
		}
		value, err := parseValue(strings.Trim(raw, " \t"))
		if err != nil {
			return fail(err.Error())
		}
		seen[identity] = true
		entries = append(entries, Assignment{key, value})
	}
	return entries, nil
}

func validKey(key string) bool {
	if key == "" {
		return false
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		if c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || i > 0 && c >= '0' && c <= '9' {
			continue
		}
		return false
	}
	return true
}

func parseValue(raw string) (string, error) {
	var value string
	if len(raw) > 0 && (raw[0] == '\'' || raw[0] == '"') {
		quote := raw[0]
		var out strings.Builder
		closed := false
		for i := 1; i < len(raw); i++ {
			c := raw[i]
			if c == quote {
				rest := strings.Trim(raw[i+1:], " \t")
				if rest != "" && !strings.HasPrefix(rest, "#") {
					return "", errors.New("unexpected text after quoted value")
				}
				closed = true
				break
			}
			if quote == '"' && c == '\\' {
				i++
				if i >= len(raw) {
					return "", errors.New("unfinished escape")
				}
				switch raw[i] {
				case '\\', '"':
					c = raw[i]
				case 'n':
					c = '\n'
				case 'r':
					c = '\r'
				case 't':
					c = '\t'
				default:
					return "", errors.New("unsupported escape")
				}
			}
			out.WriteByte(c)
		}
		if !closed {
			return "", errors.New("unterminated quoted value")
		}
		value = out.String()
	} else {
		for i := 0; i < len(raw); i++ {
			if raw[i] == '#' && (i == 0 || raw[i-1] == ' ' || raw[i-1] == '\t') {
				raw = raw[:i]
				break
			}
		}
		value = strings.TrimRight(raw, " \t")
		if strings.ContainsAny(value, "'\"`") {
			return "", errors.New("quotes must enclose the entire value")
		}
	}
	for i := 0; i+1 < len(value); i++ {
		if value[i] == '$' && (value[i+1] == '{' || value[i+1] == '(' || validKey(value[i+1:i+2])) {
			return "", errors.New("variable references and command substitution are unsupported")
		}
	}
	if strings.ContainsRune(value, '`') {
		return "", errors.New("command substitution is unsupported")
	}
	return value, nil
}

func Import(entries []Assignment, lookup func(string) (string, bool), set func(string, string) error, unset func(string) error) error {
	var imported []string
	for _, entry := range entries {
		if _, exists := lookup(entry.Key); exists {
			continue
		}
		if err := set(entry.Key, entry.Value); err != nil {
			failure := errors.New("cannot set environment variable")
			for i := len(imported) - 1; i >= 0; i-- {
				if err := unset(imported[i]); err != nil {
					failure = errors.Join(failure, errors.New("cannot roll back environment variable"))
				}
			}
			return failure
		}
		imported = append(imported, entry.Key)
	}
	return nil
}
