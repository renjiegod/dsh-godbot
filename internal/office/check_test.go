package office

import (
	"bytes"
	"encoding/json"
	"slices"
	"testing"
)

func TestOfficeCheckFindingsAndAgainst(t *testing.T) {
	left := officeCheckFixture()
	left["word/_rels/document.xml.rels"] = `<Relationships><Relationship Id="repeat" Target="missing.xml"/><Relationship Id="repeat" Target="again.xml"/><Relationship Id="head" Type="office/header" Target="header1.xml"/></Relationships>`
	before := zipFixture(t, left)
	right := officeCheckFixture()
	right["word/_rels/document.xml.rels"] = left["word/_rels/document.xml.rels"]
	right["word/document.xml"] = `<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships" xmlns:w14="http://schemas.microsoft.com/office/word/2010/wordml" xmlns:wp="http://schemas.openxmlformats.org/drawingml/2006/wordprocessingDrawing"><w:body><w:p w14:paraId="80000000"><w:r><w:t> margin </w:t><w:commentReference w:id="5"/><wp:docPr id="2"/><wp:docPr id="2"/></w:r></w:p><w:p w14:paraId="80000000"><w:r><w:t>Word</w:t></w:r></w:p><w:headerReference r:id="does-not-exist"/></w:body></w:document>`
	archive := zipFixture(t, right)

	var output, stderr bytes.Buffer
	status := Main([]string{"check", archive, "--json"}, &output, &stderr)
	var actual struct {
		OK   bool
		Data checkReport
	}
	if err := json.Unmarshal(output.Bytes(), &actual); err != nil || status != 1 || !actual.OK || stderr.Len() != 0 {
		t.Fatalf("findings status %d, output %s, stderr %s, JSON %v", status, &output, &stderr, err)
	}
	var found []string
	for _, row := range actual.Data.Findings {
		found = append(found, row.Rule)
		if row.Key != row.Rule+"|"+row.Part+"|"+row.Message {
			t.Fatalf("unstable finding key: %+v", row)
		}
	}
	want := []string{"override-absent-part", "dangling-rel", "duplicate-rel-id", "dangling-rel",
		"unknown-rel-ref", "wrong-content-type", "duplicate-docpr-id", "duplicate-paraid", "invalid-paraid", "invalid-paraid",
		"missing-xml-space", "dangling-comment"}
	if !slices.Equal(found, want) {
		t.Fatalf("findings = %v, want %v", found, want)
	}
	checkCLI(t, []string{"check", before, "--against", before, "--json"}, 0,
		`{"ok":true,"data":{"findings":[]}}`)
	filtered, err := checkOffice(archive, before)
	if err != nil || len(filtered.Findings) != 7 || filtered.Findings[0].Rule != "unknown-rel-ref" {
		t.Fatalf("filtered findings: %+v, %v", filtered, err)
	}
}

func officeCheckFixture() map[string]string {
	return map[string]string{
		"[Content_Types].xml": `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Default Extension="xml" ContentType="application/xml"/><Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/><Override PartName="/word/missing-override.xml" ContentType="application/xml"/></Types>`,
		"word/document.xml":   `<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p><w:r><w:t>Word</w:t></w:r></w:p></w:body></w:document>`,
		"word/header1.xml":    `<w:hdr xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"/>`,
	}
}
