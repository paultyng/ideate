// Package claudetrust reads and writes Claude Code's per-repo trust flag
// (projects[<root>].hasTrustDialogAccepted in ~/.claude.json).
package claudetrust

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/paultyng/ideate/internal/atomicfile"
)

const (
	trustField  = "hasTrustDialogAccepted"
	maxAttempts = 3
)

// ErrConcurrentWrite is returned by Trust when another process kept changing
// the config file between read and write.
var ErrConcurrentWrite = errors.New("claude config changed concurrently")

// beforeWrite is a test hook called after the backup is written and before
// the compare-and-write.
var beforeWrite func()

// afterWrite is a test hook called after the rename, before confirmation.
var afterWrite func()

// Key returns the config key for a repo root: absolute, symlinks resolved.
func Key(root string) (string, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("resolving %s: %w", root, err)
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", fmt.Errorf("resolving symlinks of %s: %w", abs, err)
	}
	return real, nil
}

// IsTrusted reports whether file marks key as trusted. A missing file or key
// is (false, nil); malformed JSON is an error.
func IsTrusted(file, key string) (bool, error) {
	data, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("reading %s: %w", file, err)
	}
	_, projects, err := decode(data)
	if err != nil {
		return false, fmt.Errorf("%s: %w", file, err)
	}
	raw, ok := projects[key]
	if !ok {
		return false, nil
	}
	entry, err := decodeObject(raw)
	if err != nil {
		return false, fmt.Errorf("%s: projects[%q]: %w", file, key, err)
	}
	return string(entry[trustField]) == "true", nil
}

// Trust sets projects[key].hasTrustDialogAccepted to true, preserving every
// other value. It writes <file>.ideate-bak with the pre-write bytes, retries
// when the file changes under it, and confirms the result by re-reading.
// Key order is not preserved.
func Trust(file, key string) error {
	if fi, err := os.Lstat(file); err == nil && fi.Mode()&fs.ModeSymlink != 0 {
		if file, err = filepath.EvalSymlinks(file); err != nil {
			return fmt.Errorf("resolving symlink: %w", err)
		}
	}

	for range maxAttempts {
		b0, mode, err := readCurrent(file)
		if err != nil {
			return err
		}
		out, err := merge(b0, key)
		if err != nil {
			return fmt.Errorf("%s: %w", file, err)
		}
		if b0 != nil {
			if err := atomicfile.Write(file+".ideate-bak", b0, 0o600); err != nil {
				return fmt.Errorf("writing backup: %w", err)
			}
		}
		tmp, err := writeTemp(file, out, mode)
		if err != nil {
			return err
		}
		if beforeWrite != nil {
			beforeWrite()
		}
		cur, _, err := readCurrent(file)
		if err != nil {
			_ = os.Remove(tmp)
			return err
		}
		if !bytes.Equal(cur, b0) {
			_ = os.Remove(tmp)
			continue
		}
		if err := os.Rename(tmp, file); err != nil {
			_ = os.Remove(tmp)
			return fmt.Errorf("writing %s: %w", file, err)
		}
		if afterWrite != nil {
			afterWrite()
		}
		ok, err := IsTrusted(file, key)
		if err != nil {
			return fmt.Errorf("confirming write: %w", err)
		}
		if !ok {
			return fmt.Errorf("confirming write: %s not trusted after write", key)
		}
		return nil
	}
	return ErrConcurrentWrite
}

// writeTemp fully writes data to a synced temp file beside file, so the
// final step is a rename.
func writeTemp(file string, data []byte, mode fs.FileMode) (string, error) {
	f, err := os.CreateTemp(filepath.Dir(file), ".tmp-*")
	if err != nil {
		return "", fmt.Errorf("creating temp file: %w", err)
	}
	name := f.Name()
	fail := func(err error) (string, error) {
		_ = f.Close()
		_ = os.Remove(name)
		return "", fmt.Errorf("writing temp file: %w", err)
	}
	if _, err := f.Write(data); err != nil {
		return fail(err)
	}
	if err := f.Chmod(mode); err != nil {
		return fail(err)
	}
	if err := f.Sync(); err != nil {
		return fail(err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(name)
		return "", fmt.Errorf("closing temp file: %w", err)
	}
	return name, nil
}

// readCurrent returns the file bytes (nil if missing) and the mode to write with.
func readCurrent(file string) ([]byte, fs.FileMode, error) {
	data, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, 0o600, nil
	}
	if err != nil {
		return nil, 0, fmt.Errorf("reading %s: %w", file, err)
	}
	fi, err := os.Stat(file)
	if err != nil {
		return nil, 0, fmt.Errorf("stat %s: %w", file, err)
	}
	if data == nil {
		data = []byte{}
	}
	return data, fi.Mode().Perm(), nil
}

func merge(data []byte, key string) ([]byte, error) {
	top := map[string]json.RawMessage{}
	projects := map[string]json.RawMessage{}
	if data != nil {
		var err error
		if top, projects, err = decode(data); err != nil {
			return nil, err
		}
	}
	entry := map[string]json.RawMessage{}
	if raw, ok := projects[key]; ok {
		var err error
		if entry, err = decodeObject(raw); err != nil {
			return nil, fmt.Errorf("projects[%q]: %w", key, err)
		}
	}
	entry[trustField] = json.RawMessage("true")
	var err error
	if projects[key], err = encode(entry); err != nil {
		return nil, err
	}
	if top["projects"], err = encode(projects); err != nil {
		return nil, err
	}
	return encode(top)
}

// decode returns the top-level object and its "projects" object (both
// non-nil). Missing or null projects yields an empty map.
func decode(data []byte) (top, projects map[string]json.RawMessage, err error) {
	if top, err = decodeObject(data); err != nil {
		return nil, nil, err
	}
	raw, ok := top["projects"]
	if !ok {
		return top, map[string]json.RawMessage{}, nil
	}
	if projects, err = decodeObject(raw); err != nil {
		return nil, nil, fmt.Errorf("projects: %w", err)
	}
	return top, projects, nil
}

func decodeObject(data []byte) (map[string]json.RawMessage, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	if m == nil {
		m = map[string]json.RawMessage{}
	}
	return m, nil
}

func encode(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}
