package office

import (
	"archive/zip"
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestOfficePackUnpackRoundTrip(t *testing.T) {
	source := zipFixture(t, wordFixture())
	base := t.TempDir()
	tree, output := filepath.Join(base, "parts"), filepath.Join(base, "round-trip.docx")
	if receipt, err := unpackOffice(source, tree); err != nil || receipt.Dir != tree {
		t.Fatalf("unpack = %+v, %v", receipt, err)
	}
	document := filepath.Join(tree, "word", "document.xml")
	indented, err := os.ReadFile(document)
	if err != nil || !bytes.Contains(indented, []byte("\n  <w:body>")) {
		t.Fatalf("unpacked Word XML lacked structural indentation: %v", err)
	}
	report, err := packOffice(tree, output, source)
	if err != nil || report.File != output || report.hasFindings() {
		t.Fatalf("pack = %+v, %v", report, err)
	}
	zipper, err := zip.OpenReader(output)
	if err != nil {
		t.Fatal(err)
	}
	defer zipper.Close()
	for _, part := range zipper.File {
		input, err := part.Open()
		if err != nil {
			t.Fatal(err)
		}
		content, readErr := io.ReadAll(input)
		input.Close()
		if readErr != nil || string(content) != wordFixture()[part.Name] {
			t.Fatalf("round-trip changed package member %s: %v", part.Name, readErr)
		}
	}

	old := filepath.Join(tree, "old-part.txt")
	if err := os.WriteFile(old, []byte("old generation"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := unpackOffice(source, tree); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("previous unpack member was not replaced: %v", err)
	}
}

func TestOfficeUnpackValidatesDestinationAndSwapsCompleteTrees(t *testing.T) {
	workspace := t.TempDir()
	unrelated := filepath.Join(workspace, "unrelated")
	if err := os.Mkdir(unrelated, 0o700); err != nil {
		t.Fatal(err)
	}
	ownedFile := filepath.Join(unrelated, "keep.txt")
	if err := os.WriteFile(ownedFile, []byte("retain"), 0o600); err != nil {
		t.Fatal(err)
	}
	source := zipFixture(t, wordFixture())
	if _, err := unpackOffice(source, unrelated); err == nil {
		t.Fatal("an ordinary directory was replaced")
	}
	if previous, err := os.ReadFile(ownedFile); err != nil || string(previous) != "retain" {
		t.Fatalf("unrelated contents changed: %q %v", previous, err)
	}
	bound := filepath.Join(workspace, "link")
	if err := os.Symlink(unrelated, bound); err != nil {
		t.Fatal(err)
	}
	if _, err := unpackOffice(source, bound); err == nil {
		t.Fatal("unpack followed an existing symlink")
	}
	first := wordFixture()
	first["word/generation.xml"] = "<one/>"
	second := wordFixture()
	second["word/generation.xml"] = "<two/>"
	out := filepath.Join(workspace, "race")
	archives := []string{zipFixture(t, first), zipFixture(t, second)}
	var group sync.WaitGroup
	errors := make(chan error, len(archives))
	for _, archive := range archives {
		group.Go(func() {
			_, err := unpackOffice(archive, out)
			errors <- err
		})
	}
	group.Wait()
	close(errors)
	for err := range errors {
		if err != nil {
			t.Fatal(err)
		}
	}
	content, err := os.ReadFile(filepath.Join(out, "word", "generation.xml"))
	if err != nil || (string(content) != "<one/>" && string(content) != "<two/>") {
		t.Fatalf("mixed or missing directory generation: %s %v", content, err)
	}
}

func TestOfficeXMLWhitespacePreservesMixedText(t *testing.T) {
	original := []byte(`<?xml version="1.0"?><w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><!--fixture--><w:p><w:r><w:t>  </w:t><w:t xml:space="preserve">  here   </w:t></w:r></w:p><mixed> left <leaf/> right </mixed><other><![CDATA[  ]]></other></w:document>`)
	unpacked := formatPackageXML(original, true)
	if bytes.Equal(unpacked, original) || !strings.Contains(string(unpacked), " left <leaf/> right ") {
		t.Fatalf("pretty format changed mixed text or failed to indent: %s", unpacked)
	}
	if got := formatPackageXML(unpacked, false); !bytes.Equal(got, original) {
		t.Fatalf("pack altered lexical content: %s", got)
	}
}
