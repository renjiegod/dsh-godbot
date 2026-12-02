package office

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestOfficeCleanWritesOnlyReachableParts(t *testing.T) {
	fixture := presentationFixture()
	fixture["_rels/.rels"] = `<Relationships><Relationship Id="root" Type="office/officeDocument" Target="ppt/presentation.xml"/></Relationships>`
	const slideRels = "ppt/slides/_rels/slide1.xml.rels"
	fixture[slideRels] = strings.Replace(fixture[slideRels], "</Relationships>",
		`<Relationship Id="stale" Type="office/image" Target="../media/stale.png"/></Relationships>`, 1)
	fixture["ppt/media/fixture.png"] = "visible fixture"
	fixture["ppt/media/stale.png"] = "unreferenced fixture"
	fixture["ppt/slides/slide2.xml"] = "<orphan/>"
	fixture["ppt/slides/_rels/slide2.xml.rels"] = `<Relationships><Relationship Id="orphan-media" Type="office/media" Target="../media/stale.png"/></Relationships>`
	fixture["[Content_Types].xml"] = `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Override PartName="/ppt/slides/slide2.xml" ContentType="slide"/><Default Extension="png" ContentType="image/png"/></Types>`
	input := zipFixture(t, fixture)
	before, err := os.ReadFile(input)
	if err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(t.TempDir(), "cleaned.pptx")
	var stdout, stderr bytes.Buffer
	status := Main([]string{"pptx", "clean", input, "-o", output, "--json"}, &stdout, &stderr)
	var response struct {
		OK   bool        `json:"ok"`
		Data cleanReport `json:"data"`
	}
	expected := []string{"ppt/slides/slide2.xml", "ppt/media/stale.png", "ppt/theme/theme1.xml"}
	if err := json.Unmarshal(stdout.Bytes(), &response); err != nil || status != 0 || stderr.Len() > 0 ||
		!response.OK || response.Data.File != output || !slices.Equal(response.Data.Removed, expected) {
		t.Fatalf("clean status %d, stdout %s, stderr %s, decode %v", status, &stdout, &stderr, err)
	}
	after, err := os.ReadFile(input)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("the edited archive rewrote its source: %v", err)
	}
	packageAfter, closer, err := openDocument(output)
	if err != nil {
		t.Fatal(err)
	}
	defer closer.Close()
	for _, name := range append(expected, "ppt/slides/_rels/slide2.xml.rels") {
		if packageAfter.parts[name] != nil {
			t.Errorf("removed part retained: %s", name)
		}
	}
	rel, _ := readOfficeXMLPart(packageAfter.parts[slideRels])
	types, _ := readOfficeXMLPart(packageAfter.parts["[Content_Types].xml"])
	media, _ := readOfficeXMLPart(packageAfter.parts["ppt/media/fixture.png"])
	if bytes.Contains(rel, []byte("stale")) || bytes.Contains(types, []byte("slide2")) || string(media) != fixture["ppt/media/fixture.png"] {
		t.Fatal("the edited archive kept a removed reference or changed referenced media")
	}
	checked, err := inspectPackage(packageAfter)
	if err != nil || response.Data.Check == nil || *response.Data.Check != len(checked.Findings) {
		t.Fatalf("edited archive check mismatch: %+v %v", response.Data.Check, err)
	}

	unlinked := zipFixture(t, presentationFixture())
	checkCLI(t, []string{"pptx", "clean", unlinked, "--in-place", "--json"}, 2,
		`{"ok":false,"error":{"code":"package","message":"clean would remove an unlinked document: ppt/presentation.xml"}}`)
}

func TestOfficeCleanPreviewKeepsDeckAndReachableMedia(t *testing.T) {
	fixture := presentationFixture()
	fixture["_rels/.rels"] = `<Relationships><Relationship Id="root" Type="office/officeDocument" Target="ppt/presentation.xml"/></Relationships>`
	const slideRels = "ppt/slides/_rels/slide1.xml.rels"
	fixture[slideRels] = strings.Replace(fixture[slideRels], "</Relationships>",
		`<Relationship Id="stale-image" Type="office/image" Target="../media/stale.png"/></Relationships>`, 1)
	fixture["ppt/media/fixture.png"] = "visible fixture"
	fixture["ppt/media/stale.png"] = "unreferenced fixture"
	fixture["ppt/slides/slide2.xml"] = "<orphan/>"
	archive := zipFixture(t, fixture)
	before, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	checkCLI(t, []string{"pptx", "clean", archive, "--dry-run", "--json"}, 0,
		`{"ok":true,"data":{"removed":["ppt/slides/slide2.xml","ppt/media/stale.png","ppt/theme/theme1.xml"]}}`)
	after, err := os.ReadFile(archive)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("the preview rewrote the archive: %v", err)
	}
}
