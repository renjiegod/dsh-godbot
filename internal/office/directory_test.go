package office

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestUnpackedOfficeDirectoryMatchesArchive(t *testing.T) {
	for _, test := range []struct {
		format, op string
		members    map[string]string
	}{
		{"docx", "fields", wordFixture()},
		{"pptx", "inventory", presentationFixture()},
		{"pptx", "layout", presentationFixture()},
		{"xlsx", "inventory", fixtureWorkbook()},
	} {
		t.Run(test.format+"/"+test.op, func(t *testing.T) {
			tree := createDocumentDirectory(t, test.members)
			archive := zipFixture(t, test.members)
			var actual, expected, stderr bytes.Buffer
			if status := Main([]string{test.format, test.op, archive, "--json"}, &expected, &stderr); status != 0 {
				t.Fatalf("fixture command failed with status %d, %s %s", status, &expected, &stderr)
			}
			if status := Main([]string{test.format, test.op, tree, "--json"}, &actual, &stderr); status != 0 ||
				actual.String() != expected.String() || stderr.Len() != 0 {
				t.Fatalf("directory status %d, output %s, stderr %s", status, &actual, &stderr)
			}
		})
	}
}

func TestUnpackedOfficeDirectoryRejectsLinkedMembers(t *testing.T) {
	parts := wordFixture()
	delete(parts, "word/header1.xml")
	tree := createDocumentDirectory(t, parts)
	external := filepath.Join(t.TempDir(), "outside.xml")
	if err := os.WriteFile(external, []byte("<not-in-the-package/>"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(external, filepath.Join(tree, "word", "header1.xml")); err != nil {
		t.Fatal(err)
	}
	checkCLI(t, []string{"docx", "read", tree, "--json"}, 2,
		`{"ok":false,"error":{"code":"package","message":"unsupported member word/header1.xml"}}`)
}

func createDocumentDirectory(t *testing.T, parts map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for name, contents := range parts {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}
