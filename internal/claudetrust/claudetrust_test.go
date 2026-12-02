package claudetrust

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func decodeFile(t *testing.T, path string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("invalid JSON %q: %v", data, err)
	}
	return m
}

func mustTrusted(t *testing.T, file, key string, want bool) {
	t.Helper()
	got, err := IsTrusted(file, key)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("IsTrusted(%q) = %v, want %v", key, got, want)
	}
}

func TestIsTrustedClasses(t *testing.T) {
	cases := map[string]struct {
		content string // empty string means missing file
		want    bool
		wantErr bool
	}{
		"missing file":          {content: "", want: false},
		"missing projects":      {content: `{"a":1}`, want: false},
		"null projects":         {content: `{"projects":null}`, want: false},
		"missing key":           {content: `{"projects":{"/other":{"hasTrustDialogAccepted":true}}}`, want: false},
		"entry without field":   {content: `{"projects":{"/r":{"x":1}}}`, want: false},
		"field false":           {content: `{"projects":{"/r":{"hasTrustDialogAccepted":false}}}`, want: false},
		"field non-bool string": {content: `{"projects":{"/r":{"hasTrustDialogAccepted":"true"}}}`, want: false},
		"field true":            {content: `{"projects":{"/r":{"hasTrustDialogAccepted":true}}}`, want: true},
		"malformed":             {content: `{"projects":`, wantErr: true},
		"projects not object":   {content: `{"projects":[]}`, wantErr: true},
		"entry not object":      {content: `{"projects":{"/r":5}}`, wantErr: true},
		"empty file":            {content: " ", wantErr: true},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "claude.json")
			if c.content != "" {
				write(t, file, c.content)
			}
			got, err := IsTrusted(file, "/r")
			if (err != nil) != c.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, c.wantErr)
			}
			if got != c.want {
				t.Fatalf("got %v, want %v", got, c.want)
			}
		})
	}
}

func TestTrustMissingFile(t *testing.T) {
	file := filepath.Join(t.TempDir(), "claude.json")
	if err := Trust(file, "/r"); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"projects": map[string]any{"/r": map[string]any{"hasTrustDialogAccepted": true}}}
	if got := decodeFile(t, file); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	fi, _ := os.Stat(file)
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v", fi.Mode().Perm())
	}
	if _, err := os.Stat(file + ".ideate-bak"); !os.IsNotExist(err) {
		t.Fatalf("backup should not exist for a created file: %v", err)
	}
}

func TestTrustMergePreservesOthers(t *testing.T) {
	const before = `{
  "numStartups": 12,
  "nested": {"a": [1, 2, {"b": null}], "big": 12345678901234567890},
  "projects": {
    "/other": {"hasTrustDialogAccepted": true, "allowedTools": ["x"]},
    "/r": {"allowedTools": ["Bash"], "hasTrustDialogAccepted": false, "mcpServers": {}}
  }
}`
	cases := map[string]string{
		"existing entry":   before,
		"missing projects": `{"numStartups": 12, "nested": {"a": [1, 2, {"b": null}], "big": 12345678901234567890}}`,
		"null projects":    `{"projects": null, "numStartups": 12}`,
		"new key":          `{"numStartups": 12, "projects": {"/other": {"k": "v"}}}`,
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "claude.json")
			write(t, file, content)
			var want map[string]any
			dec := json.NewDecoder(strings.NewReader(content))
			dec.UseNumber()
			if err := dec.Decode(&want); err != nil {
				t.Fatal(err)
			}
			if err := Trust(file, "/r"); err != nil {
				t.Fatal(err)
			}
			mustTrusted(t, file, "/r", true)

			data, _ := os.ReadFile(file)
			var got map[string]any
			dec = json.NewDecoder(bytes.NewReader(data))
			dec.UseNumber()
			if err := dec.Decode(&got); err != nil {
				t.Fatal(err)
			}
			projects, _ := want["projects"].(map[string]any)
			if projects == nil {
				projects = map[string]any{}
			}
			entry, _ := projects["/r"].(map[string]any)
			if entry == nil {
				entry = map[string]any{}
			}
			entry["hasTrustDialogAccepted"] = true
			projects["/r"] = entry
			want["projects"] = projects
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("got  %v\nwant %v", got, want)
			}
		})
	}
}

func TestTrustIdempotent(t *testing.T) {
	file := filepath.Join(t.TempDir(), "claude.json")
	for range 2 {
		if err := Trust(file, "/r"); err != nil {
			t.Fatal(err)
		}
	}
	mustTrusted(t, file, "/r", true)
}

func TestTrustTwoKeys(t *testing.T) {
	file := filepath.Join(t.TempDir(), "claude.json")
	for _, k := range []string{"/a", "/b"} {
		if err := Trust(file, k); err != nil {
			t.Fatal(err)
		}
	}
	mustTrusted(t, file, "/a", true)
	mustTrusted(t, file, "/b", true)
	mustTrusted(t, file, "/c", false)
}

func TestTrustDoesNotEscapeHTML(t *testing.T) {
	file := filepath.Join(t.TempDir(), "claude.json")
	write(t, file, `{"cmd": "a<b>&c", "projects": {"/r": {"note": "<>&"}}}`)
	if err := Trust(file, "/r"); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(file)
	if !bytes.Contains(data, []byte("a<b>&c")) || !bytes.Contains(data, []byte(`"<>&"`)) {
		t.Fatalf("HTML escaped: %s", data)
	}
	if bytes.Contains(data, []byte("\\u003")) {
		t.Fatalf("HTML escaped: %s", data)
	}
}

func TestTrustMalformedLeavesFileUntouched(t *testing.T) {
	for name, content := range map[string]string{
		"truncated":           `{"projects": {"/r": `,
		"projects not object": `{"projects": "x"}`,
		"entry not object":    `{"projects": {"/r": []}}`,
		"top not object":      `[1]`,
	} {
		t.Run(name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "claude.json")
			write(t, file, content)
			if err := Trust(file, "/r"); err == nil {
				t.Fatal("expected error")
			}
			got, _ := os.ReadFile(file)
			if string(got) != content {
				t.Fatalf("file changed: %q", got)
			}
			if _, err := os.Stat(file + ".ideate-bak"); !os.IsNotExist(err) {
				t.Fatalf("backup written for malformed file: %v", err)
			}
		})
	}
}

func TestTrustBackupHoldsPreWriteBytes(t *testing.T) {
	file := filepath.Join(t.TempDir(), "claude.json")
	const before = `{"a":   1,"projects":{}}`
	write(t, file, before)
	if err := Trust(file, "/r"); err != nil {
		t.Fatal(err)
	}
	bak, err := os.ReadFile(file + ".ideate-bak")
	if err != nil {
		t.Fatal(err)
	}
	if string(bak) != before {
		t.Fatalf("backup = %q, want %q", bak, before)
	}
	fi, _ := os.Stat(file + ".ideate-bak")
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("backup mode = %v", fi.Mode().Perm())
	}

	// Second write overwrites the backup with the then-current bytes.
	cur, _ := os.ReadFile(file)
	if err := Trust(file, "/s"); err != nil {
		t.Fatal(err)
	}
	bak, _ = os.ReadFile(file + ".ideate-bak")
	if !bytes.Equal(bak, cur) {
		t.Fatalf("backup not refreshed: %q", bak)
	}
}

func TestTrustPreservesMode(t *testing.T) {
	file := filepath.Join(t.TempDir(), "claude.json")
	write(t, file, `{}`)
	if err := os.Chmod(file, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := Trust(file, "/r"); err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Stat(file)
	if fi.Mode().Perm() != 0o640 {
		t.Fatalf("mode = %v, want 0640", fi.Mode().Perm())
	}
}

func TestTrustSymlinkedConfig(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "real", "claude.json")
	if err := os.Mkdir(filepath.Dir(target), 0o700); err != nil {
		t.Fatal(err)
	}
	write(t, target, `{"keep":true}`)
	link := filepath.Join(dir, "link.json")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := Trust(link, "/r"); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Lstat(link)
	if err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("symlink replaced: %v %v", fi, err)
	}
	mustTrusted(t, target, "/r", true)
	if decodeFile(t, target)["keep"] != true {
		t.Fatal("other key lost")
	}
}

func TestTrustConcurrentChangeSurvives(t *testing.T) {
	file := filepath.Join(t.TempDir(), "claude.json")
	write(t, file, `{"projects":{"/x":{"hasTrustDialogAccepted":true}}}`)
	calls := 0
	beforeWrite = func() {
		calls++
		if calls == 1 {
			write(t, file, `{"other":"process","projects":{"/x":{"hasTrustDialogAccepted":true},"/y":{"z":1}}}`)
		}
	}
	t.Cleanup(func() { beforeWrite = nil })

	if err := Trust(file, "/r"); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("attempts = %d, want 2", calls)
	}
	got := decodeFile(t, file)
	if got["other"] != "process" {
		t.Fatalf("other process's change lost: %v", got)
	}
	mustTrusted(t, file, "/r", true)
	mustTrusted(t, file, "/x", true)
	if _, ok := got["projects"].(map[string]any)["/y"]; !ok {
		t.Fatalf("other process's project lost: %v", got)
	}
}

func TestTrustConcurrentChangeGivesUp(t *testing.T) {
	file := filepath.Join(t.TempDir(), "claude.json")
	write(t, file, `{}`)
	n := 0
	beforeWrite = func() {
		n++
		write(t, file, `{"n":`+string(rune('0'+n))+`}`)
	}
	t.Cleanup(func() { beforeWrite = nil })

	err := Trust(file, "/r")
	if !errors.Is(err, ErrConcurrentWrite) {
		t.Fatalf("err = %v, want ErrConcurrentWrite", err)
	}
	if n != 3 {
		t.Fatalf("attempts = %d, want 3", n)
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(file), ".tmp-*")); len(left) != 0 {
		t.Fatalf("temp files left: %v", left)
	}
	mustTrusted(t, file, "/r", false)
}

func TestTrustConcurrentCreate(t *testing.T) {
	file := filepath.Join(t.TempDir(), "claude.json")
	calls := 0
	beforeWrite = func() {
		calls++
		if calls == 1 {
			write(t, file, `{"created":"elsewhere"}`)
		}
	}
	t.Cleanup(func() { beforeWrite = nil })
	if err := Trust(file, "/r"); err != nil {
		t.Fatal(err)
	}
	if decodeFile(t, file)["created"] != "elsewhere" {
		t.Fatal("concurrently created file overwritten")
	}
}

func TestKeyResolvesSymlinks(t *testing.T) {
	real := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	a, err := Key(real)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Key(link)
	if err != nil {
		t.Fatal(err)
	}
	if a != b {
		t.Fatalf("keys differ: %q vs %q", a, b)
	}
	// On macOS t.TempDir() is /var/..., which resolves to /private/var/....
	if rel, err := Key(filepath.Join(real, "..", filepath.Base(real))); err != nil || rel != a {
		t.Fatalf("relative form: %q, %v", rel, err)
	}
	if _, err := Key(filepath.Join(real, "missing")); err == nil {
		t.Fatal("expected error for missing path")
	}
}

func TestTrustConfirmsAfterWrite(t *testing.T) {
	file := filepath.Join(t.TempDir(), "claude.json")
	write(t, file, `{}`)
	afterWrite = func() { write(t, file, `{}`) }
	t.Cleanup(func() { afterWrite = nil })
	if err := Trust(file, "/r"); err == nil {
		t.Fatal("expected error when key is not trusted after write")
	}
}
