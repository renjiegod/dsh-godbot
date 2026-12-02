package office

import (
	"bytes"
	"strings"
	"testing"
)

func TestPresentationInventory(t *testing.T) {
	deck := zipFixture(t, presentationFixture())
	checkCLI(t, []string{"pptx", "inventory", deck, "--json"}, 0, `
	{"ok":true,"data":{"slideSize":{"cx":10,"cy":7.5},"themeFonts":{"major":"Display","minor":"Body"},"slides":[
	{"position":1,"part":"ppt/slides/slide1.xml","sldId":"256","layout":"Fixture layout","hidden":true,"notes":"Keep this note.","shapes":[
		{"id":"2","name":"Layout placeholder","kind":"text","placeholder":{"type":"body","idx":"1"},
		 "box":{"x":1.13,"y":0,"w":2,"h":1},"text":[{"text":"Styled","runs":[{"text":"Styled","font":"Local","size":14.5}]}]},
		{"id":"3","name":"Master placeholder","kind":"text","placeholder":{"type":"title","idx":null},
		 "box":{"x":0,"y":1,"w":10,"h":1},"text":[{"text":"Master text","runs":[{"text":"Master text"}]}]},
		{"id":"4","name":"Fixture group","kind":"group"},
		{"id":"5","name":"Picture","kind":"picture","box":{"x":2,"y":2,"w":2,"h":2},"media":"ppt/media/fixture.png","inGroup":"Fixture group"},
		{"id":"6","name":"Fixture chart","kind":"chart","box":{"x":0,"y":0,"w":1,"h":1}}]},
	{"position":2,"part":"ppt/slides/missing.xml","missing":true}]}}`)
	checkCLI(t, []string{"pptx", "inventory", "--slides", "ppt/slides/missing.xml", deck}, 0, `
	{"slideSize":{"cx":10,"cy":7.5},"themeFonts":{"major":"Display","minor":"Body"},
	 "slides":[{"position":2,"part":"ppt/slides/missing.xml","missing":true}]}`)
	checkCLI(t, []string{"pptx", "inventory", deck, "--slides=unknown", "--slides=0"}, 0, `
	{"slideSize":{"cx":10,"cy":7.5},"themeFonts":{"major":"Display","minor":"Body"},"slides":[]}`)
}

func TestPresentationLayoutReadOnly(t *testing.T) {
	clean := zipFixture(t, presentationFixture())
	checkCLI(t, []string{"pptx", "layout", clean}, 0,
		`{"findings":[],"autofitApplied":[],"note":"Text overflowing inside a box still needs a render to see."}`)
	fixture := presentationFixture()
	master := "ppt/slideMasters/slideMaster1.xml"
	fixture[master] = strings.Replace(fixture[master], `y="914400"`, `y="457200"`, 1)
	content := "ppt/slides/slide1.xml"
	fixture[content] = strings.Replace(fixture[content], `<p:xfrm><a:off x="0"`, `<p:xfrm><a:off x="-914400"`, 1)
	findings := zipFixture(t, fixture)
	checkCLI(t, []string{"pptx", "layout", "--json", findings}, 1,
		`{"ok":true,"data":{"findings":[
			{"slide":1,"rule":"off-slide","shape":"Fixture chart","box":{"x":-1,"y":0,"w":1,"h":1}},
			{"slide":1,"rule":"overlap","shapes":["Layout placeholder","Master placeholder"],"area":1,"shareOfSmaller":0.5}],
			"autofitApplied":[],"note":"Text overflowing inside a box still needs a render to see."}}`)
	var stdout, stderr bytes.Buffer
	status := Main([]string{"pptx", "layout", findings}, &stdout, &stderr)
	if status != 1 || stdout.String() != "undefined: undefined\nundefined: undefined\n" || stderr.Len() != 0 {
		t.Fatalf("plain findings status %d, stdout %q, stderr %q", status, stdout.String(), stderr.String())
	}
}

func presentationFixture() map[string]string {
	return map[string]string{
		"[Content_Types].xml":                          `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"/>`,
		"ppt/presentation.xml":                         `<p:presentation xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><p:sldIdLst><p:sldId id="256" r:id="first"/><p:sldId id="257" r:id="missing"/><p:sldId id="258" r:id="unbound"/></p:sldIdLst><p:sldSz cx="9144000" cy="6858000"/></p:presentation>`,
		"ppt/_rels/presentation.xml.rels":              `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="first" Type="office/slide" Target="slides/slide1.xml"/><Relationship Id="missing" Type="office/slide" Target="slides/missing.xml"/></Relationships>`,
		"ppt/slides/slide1.xml":                        `<p:sld xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships" xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main" show="0"><p:cSld><p:spTree><p:sp><p:nvSpPr><p:cNvPr id="2" name="Layout placeholder"/><p:nvPr><p:ph idx="1"/></p:nvPr></p:nvSpPr><p:txBody><a:p><a:r><a:rPr sz="1450"><a:latin typeface="Local"/></a:rPr><a:t>Styled</a:t></a:r></a:p></p:txBody></p:sp><p:sp><p:nvSpPr><p:cNvPr id="3" name="Master placeholder"/><p:nvPr><p:ph type="title"/></p:nvPr></p:nvSpPr><p:txBody><a:p><a:r><a:t>Master text</a:t></a:r></a:p></p:txBody></p:sp><p:grpSp><p:nvGrpSpPr><p:cNvPr id="4" name="Fixture group"/></p:nvGrpSpPr><p:grpSpPr><a:xfrm><a:off x="914400" y="914400"/><a:ext cx="3657600" cy="3657600"/><a:chOff x="0" y="0"/><a:chExt cx="1828800" cy="1828800"/></a:xfrm></p:grpSpPr><p:pic><p:nvPicPr><p:cNvPr id="5" name="Picture"/></p:nvPicPr><p:blipFill><a:blip r:embed="image"/></p:blipFill><p:spPr><a:xfrm><a:off x="457200" y="457200"/><a:ext cx="914400" cy="914400"/></a:xfrm></p:spPr></p:pic></p:grpSp><p:graphicFrame><p:nvGraphicFramePr><p:cNvPr id="6" name="Fixture chart"/></p:nvGraphicFramePr><p:xfrm><a:off x="0" y="0"/><a:ext cx="914400" cy="914400"/></p:xfrm><a:graphic><a:graphicData uri="office/chart"/></a:graphic></p:graphicFrame></p:spTree></p:cSld></p:sld>`,
		"ppt/slides/_rels/slide1.xml.rels":             `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="layout" Type="office/slideLayout" Target="../slideLayouts/slideLayout1.xml"/><Relationship Id="notes" Type="office/notesSlide" Target="../notesSlides/notesSlide1.xml"/><Relationship Id="image" Type="office/image" Target="../media/fixture.png"/></Relationships>`,
		"ppt/slideLayouts/slideLayout1.xml":            `<p:sldLayout xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main" xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main"><p:cSld name="Fixture layout"><p:spTree><p:sp><p:nvSpPr><p:nvPr><p:ph idx="1"/></p:nvPr></p:nvSpPr><p:spPr><a:xfrm><a:off x="1028700"/><a:ext cx="1828800" cy="914400"/></a:xfrm></p:spPr></p:sp></p:spTree></p:cSld></p:sldLayout>`,
		"ppt/slideLayouts/_rels/slideLayout1.xml.rels": `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="master" Type="office/slideMaster" Target="../slideMasters/slideMaster1.xml"/></Relationships>`,
		"ppt/slideMasters/slideMaster1.xml":            `<p:sldMaster xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main" xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main"><p:cSld><p:spTree><p:sp><p:nvSpPr><p:nvPr><p:ph type="title"/></p:nvPr></p:nvSpPr><p:spPr><a:xfrm><a:off y="914400"/><a:ext cx="9144000" cy="914400"/></a:xfrm></p:spPr></p:sp></p:spTree></p:cSld></p:sldMaster>`,
		"ppt/notesSlides/notesSlide1.xml":              `<p:notes xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main" xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main"><p:cSld><p:spTree><p:sp><p:txBody><a:p><a:r><a:t>Keep this note.</a:t></a:r></a:p></p:txBody></p:sp><p:sp><p:txBody><a:p><a:r><a:t>Slide Number</a:t></a:r></a:p></p:txBody></p:sp><p:sp><p:txBody><a:p><a:r><a:t>1</a:t></a:r></a:p></p:txBody></p:sp></p:spTree></p:cSld></p:notes>`,
		"ppt/theme/theme1.xml":                         `<a:theme xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main"><a:themeElements><a:fontScheme><a:majorFont><a:latin typeface="Display"/></a:majorFont><a:minorFont><a:latin typeface="Body"/></a:minorFont></a:fontScheme></a:themeElements></a:theme>`,
	}
}
