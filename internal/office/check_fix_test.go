package office

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestOfficeCheckFixAndReopen(t *testing.T) {
	fixture := officeCheckFixture()
	fixture["[Content_Types].xml"] = `<ct:Types xmlns:ct="http://schemas.openxmlformats.org/package/2006/content-types"><ct:Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/><ct:Override PartName="/[Content_Types].xml" ContentType="application/xml"/><ct:Override PartName="/word/missing-override.xml" ContentType="application/xml"/><ct:Override PartName="/word/document.xml" ContentType='application/xml'/></ct:Types>`
	fixture["_rels/.rels"] = `<Relationships><Relationship Id="main" Type="office/officeDocument" Target="word/document.xml"/><Relationship Id="gone" Type="office/header" Target="missing.xml"/><Relationship Id="ext" Type="office/hyperlink" Target="https://example.invalid/never" TargetMode="External"/></Relationships>`
	fixture["word/document.xml"] = `<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main" xmlns:e="http://schemas.microsoft.com/office/word/2010/wordml" xmlns:wp="http://schemas.openxmlformats.org/drawingml/2006/wordprocessingDrawing"><w:body><w:p e:paraId='80000000'><w:r><w:t data="xml:space='wrong'" xml:space = 'default'>&#32;Word&amp;</w:t><wp:docPr id="2"/><wp:docPr id='2'/><wp:docPr/></w:r></w:p><w:p e:paraId="00000001"><w:r><w:t>plain</w:t></w:r></w:p></w:body></w:document>`
	fixture["word/untyped.bin"] = "untouched binary content"
	archive := zipFixture(t, fixture)
	original, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "fixed.docx")
	checkCLI(t, []string{"check", archive, "--fix", "-o", out, "--json"}, 1,
		`{"ok":true,"data":{"fixed":["word/document.xml","word/document.xml","word/document.xml","-word/missing-override.xml","+word/header1.xml","/#gone"],"findings":[{"rule":"no-content-type","part":"word/untyped.bin","key":"no-content-type|word/untyped.bin|word/untyped.bin has no Default or Override","message":"word/untyped.bin has no Default or Override"}]}}`)
	after, err := os.ReadFile(archive)
	if err != nil || !bytes.Equal(after, original) {
		t.Fatalf("source changed: %v", err)
	}
	pkg, opened, err := openDocument(out)
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	text, err := readOfficeXMLPart(pkg.parts["word/document.xml"])
	if err != nil || !bytes.Contains(text, []byte(`data="xml:space='wrong'" xml:space = 'preserve'>`)) ||
		!bytes.Contains(text, []byte(`<wp:docPr id='3'/><wp:docPr id="4"/>`)) ||
		!bytes.Contains(text, []byte(`e:paraId='00000002'`)) {
		t.Fatalf("unexpected repair %s: %v", text, err)
	}
	links, err := readOfficeXMLPart(pkg.parts["_rels/.rels"])
	if err != nil || bytes.Contains(links, []byte(`Id="gone"`)) || !bytes.Contains(links, []byte(`TargetMode="External"`)) {
		t.Fatalf("unexpected relationships %s: %v", links, err)
	}
	binary, err := readOfficeXMLPart(pkg.parts["word/untyped.bin"])
	if err != nil || string(binary) != fixture["word/untyped.bin"] {
		t.Fatalf("non-XML part changed: %q, %v", binary, err)
	}
	checkCLI(t, []string{"check", out, "--fix", "--in-place", "--json"}, 1,
		`{"ok":true,"data":{"fixed":[],"findings":[{"rule":"no-content-type","part":"word/untyped.bin","key":"no-content-type|word/untyped.bin|word/untyped.bin has no Default or Override","message":"word/untyped.bin has no Default or Override"}]}}`)
}

func TestOfficeCheckFixDirectoryAndOutputRefusal(t *testing.T) {
	archive := zipFixture(t, officeCheckFixture())
	parent := t.TempDir()
	source := filepath.Join(parent, "unpacked")
	if _, err := unpackOffice(archive, source); err != nil {
		t.Fatal(err)
	}
	if status := Main([]string{"check", source, "--fix", "--in-place"}, io.Discard, io.Discard); status != 0 {
		t.Fatalf("directory repair exit code: %d", status)
	}
	checkCLI(t, []string{"check", source, "--json"}, 0,
		`{"ok":true,"data":{"findings":[]}}`)
	linked := filepath.Join(parent, "linked.docx")
	if err := os.Symlink(archive, linked); err != nil {
		t.Fatal(err)
	}
	if status := Main([]string{"check", archive, "--fix", "-o", linked}, io.Discard, io.Discard); status != 2 {
		t.Fatalf("repair to symlink exit code: %d", status)
	}
}
