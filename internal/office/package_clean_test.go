package office

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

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
