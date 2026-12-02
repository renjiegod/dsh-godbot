package office

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

func TestEditPresentationSlides(t *testing.T) {
	const (
		part1 = "ppt/slides/slide1.xml"
		part2 = "ppt/slides/slide2.xml"
		part4 = "ppt/slides/slide4.xml"
	)
	fixture := editableSlidesFixture()
	input := zipFixture(t, fixture)
	raw, err := os.ReadFile(input)
	if err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(t.TempDir(), "edited.pptx")
	checkCLI(t, []string{"pptx", "slides", input, "--order", "4,1,1,1", "-o", output, "--json"}, 0,
		`{"ok":true,"data":{"file":`+strconv.Quote(output)+`,"order":[4,1,1,1],"duplicated":[1,1],"removed":["ppt/slides/slide2.xml","ppt/slides/slide3.xml"]}}`)
	if after, err := os.ReadFile(input); err != nil || !bytes.Equal(after, raw) {
		t.Fatalf("source was changed: %v", err)
	}
	pkg, closer, err := openDocument(output)
	if err != nil {
		t.Fatal(err)
	}
	defer closer.Close()
	main, err := pkg.xml(presentationMain)
	if err != nil {
		t.Fatal(err)
	}
	refs, err := presentationParts(pkg, main)
	if err != nil {
		t.Fatal(err)
	}
	var parts, ids []string
	for _, ref := range refs {
		parts = append(parts, ref.part)
		ids = append(ids, *ref.id)
	}
	if !reflect.DeepEqual(parts, []string{part4, part1, "ppt/slides/slide5.xml", "ppt/slides/slide6.xml"}) ||
		!reflect.DeepEqual(ids, []string{"259", "256", "260", "261"}) {
		t.Fatalf("slide order %v / IDs %v", parts, ids)
	}
	if pkg.parts[part2] != nil || pkg.parts["ppt/slides/slide3.xml"] != nil {
		t.Fatal("omitted slides still in edited archive")
	}
	for i, slide := range parts[2:] {
		duplicate := strconv.Itoa(i + 2)
		rels, err := pkg.relationships(slide)
		if err != nil {
			t.Fatal(err)
		}
		notes := "ppt/notesSlides/notesSlide" + duplicate + ".xml"
		chart := "ppt/charts/chart" + duplicate + ".xml"
		assertSlideTarget(t, pkg, slide, "notes", notes)
		assertSlideTarget(t, pkg, slide, "chart", chart)
		assertSlideTarget(t, pkg, slide, "image", "ppt/media/badge.png")
		assertSlideTarget(t, pkg, notes, "slide", slide)
		assertSlideTarget(t, pkg, chart, "book", "ppt/embeddings/Data"+duplicate+".xlsx")
		if rels["link"].mode != "External" || rels["link"].target != "https://example.invalid/?a=1&b=2" {
			t.Fatalf("external link %v", rels["link"])
		}
		for cloned, original := range map[string]string{
			slide: part1, notes: "ppt/notesSlides/notesSlide1.xml", chart: "ppt/charts/chart1.xml",
			"ppt/embeddings/Data" + duplicate + ".xlsx": "ppt/embeddings/Data1.xlsx",
		} {
			content, err := readOfficeXMLPart(pkg.parts[cloned])
			if err != nil || string(content) != fixture[original] {
				t.Fatalf("copied part %s changed: %v", cloned, err)
			}
		}
	}
	rels, err := pkg.relationships(presentationMain)
	if err != nil {
		t.Fatal(err)
	}
	if rels["rId1"].target != "slides/slide5.xml" || rels["rId3"].target != "slides/slide6.xml" || rels["rId2"].target != "slides/slide4.xml" {
		t.Fatalf("relationship ID allocation resulted in %v", rels)
	}
	checkCLI(t, []string{"check", output, "--json"}, 0, `{"ok":true,"data":{"findings":[]}}`)

	checkCLI(t, []string{"pptx", "slides", output, "--order", "2,1", "--in-place", "--json"}, 0,
		`{"ok":true,"data":{"file":`+strconv.Quote(output)+`,"order":[2,1],"duplicated":[],"removed":["ppt/slides/slide5.xml","ppt/slides/slide6.xml","ppt/notesSlides/notesSlide2.xml","ppt/charts/chart2.xml","ppt/embeddings/Data2.xlsx","ppt/notesSlides/notesSlide3.xml","ppt/charts/chart3.xml","ppt/embeddings/Data3.xlsx"]}}`)
	checkCLI(t, []string{"check", output, "--json"}, 0, `{"ok":true,"data":{"findings":[]}}`)
}

func TestEditPresentationInvalidOrderLeavesArchiveUntouched(t *testing.T) {
	input := zipFixture(t, editableSlidesFixture())
	raw, err := os.ReadFile(input)
	if err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(t.TempDir(), "never.pptx")
	for _, args := range [][]string{{"-o", output}, {"--in-place"}} {
		checkCLI(t, append([]string{"pptx", "slides", input, "--order", "4,1,1,12", "--json"}, args...), 2,
			`{"ok":false,"error":{"code":"error","message":"no slide at position 12"}}`)
	}
	if _, err := os.Stat(output); !os.IsNotExist(err) {
		t.Fatalf("partial result committed: %v", err)
	}
	if after, err := os.ReadFile(input); err != nil || !bytes.Equal(after, raw) {
		t.Fatalf("source was changed: %v", err)
	}
}

func assertSlideTarget(t *testing.T, pkg *documentPackage, owner, id, want string) {
	t.Helper()
	rels, err := pkg.relationships(owner)
	if err != nil {
		t.Fatal(err)
	}
	target, err := followPart(owner, rels[id])
	if err != nil || target != want || pkg.parts[target] == nil {
		t.Fatalf("%s %s = %s, expected %s: %v", owner, id, target, want, err)
	}
}

func editableSlidesFixture() map[string]string {
	const (
		pNS = presentationNS
		rNS = relationshipNamespace
		aNS = drawingNS
	)
	slide := `<p:sld xmlns:p="` + pNS + `" xmlns:r="` + rNS + `" xmlns:a="` + aNS + `"><p:cSld><p:spTree><p:pic><a:blip r:embed="image"/></p:pic><p:graphicFrame><a:graphicData r:id="chart"/></p:graphicFrame><p:sp><a:hlinkClick r:id="link"/></p:sp></p:spTree></p:cSld></p:sld>`
	plain := `<p:sld xmlns:p="` + pNS + `"><p:cSld><p:spTree/></p:cSld></p:sld>`
	manifest := `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/><Default Extension="xml" ContentType="application/xml"/><Default Extension="png" ContentType="image/png"/><Default Extension="xlsx" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"/>`
	overrides := []string{"ppt/presentation.xml", "ppt/slides/slide1.xml", "ppt/slides/slide2.xml", "ppt/slides/slide3.xml", "ppt/slides/slide4.xml", "ppt/notesSlides/notesSlide1.xml", "ppt/charts/chart1.xml"}
	for _, name := range overrides {
		kind := "presentationml.slide+xml"
		switch {
		case name == presentationMain:
			kind = "presentationml.presentation.main+xml"
		case strings.Contains(name, "/notesSlides/"):
			kind = "presentationml.notesSlide+xml"
		case strings.Contains(name, "/charts/"):
			kind = "drawingml.chart+xml"
		}
		manifest += `<Override PartName="/` + name + `" ContentType="` + officeContentType + kind + `"/>`
	}
	manifest += "</Types>"
	rels := func(inner string) string {
		return `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">` + strings.ReplaceAll(inner, "rel/", rNS+"/") + "</Relationships>"
	}
	return map[string]string{
		contentTypeManifest:                          manifest,
		"_rels/.rels":                                rels(`<Relationship Id="main" Type="rel/officeDocument" Target="ppt/presentation.xml"/>`),
		presentationMain:                             `<p:presentation xmlns:p="` + pNS + `" xmlns:r="` + rNS + `"><p:sldIdLst><p:sldId id="256" r:id="first"/><p:sldId id="257" r:id="second"/><p:sldId id="258" r:id="third"/><p:sldId id="259" r:id="rId2"/></p:sldIdLst><p:sldSz cx="9144000" cy="6858000"/></p:presentation>`,
		presentationRels:                             rels(`<Relationship Id="first" Type="rel/slide" Target="slides/slide1.xml"/><Relationship Id="second" Type="rel/slide" Target="slides/slide2.xml"/><Relationship Id="third" Type="rel/slide" Target="slides/slide3.xml"/><Relationship Id="rId2" Type="rel/slide" Target="slides/slide4.xml"/>`),
		"ppt/slides/slide1.xml":                      slide,
		"ppt/slides/slide2.xml":                      plain,
		"ppt/slides/slide3.xml":                      plain,
		"ppt/slides/slide4.xml":                      plain,
		"ppt/slides/_rels/slide1.xml.rels":           rels(`<Relationship Id="notes" Type="rel/notesSlide" Target="../notesSlides/notesSlide1.xml"/><Relationship Id="chart" Type="rel/chart" Target="../charts/chart1.xml"/><Relationship Id="image" Type="rel/image" Target="../media/badge.png"/><Relationship Id="link" Type="rel/hyperlink" Target="https://example.invalid/?a=1&amp;b=2" TargetMode="External"/>`),
		"ppt/notesSlides/notesSlide1.xml":            `<p:notes xmlns:p="` + pNS + `"><p:cSld/></p:notes>`,
		"ppt/notesSlides/_rels/notesSlide1.xml.rels": rels(`<Relationship Id="slide" Type="rel/slide" Target="../slides/slide1.xml"/>`),
		"ppt/charts/chart1.xml":                      `<chart xmlns:r="` + rNS + `"><externalData r:id="book"/></chart>`,
		"ppt/charts/_rels/chart1.xml.rels":           rels(`<Relationship Id="book" Type="rel/package" Target="../embeddings/Data1.xlsx"/>`),
		"ppt/embeddings/Data1.xlsx":                  "fixture workbook payload",
		"ppt/media/badge.png":                        "fixture image payload",
	}
}
