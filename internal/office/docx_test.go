package office

import "testing"

func TestWordCLIReadAndFields(t *testing.T) {
	doc := zipFixture(t, wordFixture())
	checkCLI(t, []string{"docx", "read", doc, "--json"}, 0, `{"ok":true,"data":{
		"blocks":[
			{"id":"p1","type":"paragraph","style":"Title","text":"Hello & world\t新\nnewmoved","comments":[{"commentId":"7"}]},
			{"id":"t1","type":"table","rows":[[{"text":"cell two","gridSpan":2,"vMerge":"restart"},{"text":"","vMerge":"continue"}]]},
			{"id":"p2","type":"paragraph","text":"42TITLE9","deletedParagraphMark":true}],
		"sections":[{"kind":"header","type":"default","part":"word/header1.xml","text":"Example header\nPage 1"},
			{"kind":"footer","type":"first","part":"word/footer1.xml","text":"Example footer"}],
		"notes":[{"kind":"footnote","id":"2","text":"a note second paragraph"}],
		"comments":[{"id":"7","author":"Reviewer","initials":"R","date":null,"text":"Looks fine.","anchorsTo":"p1"}]}}`)
	checkCLI(t, []string{"docx", "read", doc, "--changes"}, 0, `{
		"blocks":[
			{"id":"p1","type":"paragraph","style":"Title","text":"Hello & world\t新\n{+new (Ana)+}{-old (Ana)-}{<move moved-range>{<elsewhere (Lee)<}{end}{>moved (Lee)>}{~fmt~}","comments":[{"commentId":"7"}]},
			{"id":"t1","type":"table","rows":[[{"text":"cell two","gridSpan":2,"vMerge":"restart"},{"text":"","vMerge":"continue"}]]},
			{"id":"p2","type":"paragraph","text":"{- ()-}42TITLE9","deletedParagraphMark":true}],
		"sections":[{"kind":"header","type":"default","part":"word/header1.xml","text":"Example header\nPage 1"},
			{"kind":"footer","type":"first","part":"word/footer1.xml","text":"Example footer"}],
		"notes":[{"kind":"footnote","id":"2","text":"a note second paragraph"}],
		"comments":[{"id":"7","author":"Reviewer","initials":"R","date":null,"text":"Looks fine.","anchorsTo":"p1"}]}`)
	checkCLI(t, []string{"docx", "fields", doc, "--json"}, 0, `{"ok":true,"data":[
		{"part":"word/document.xml","kind":"simple","instruction":"SEQ Table","result":"42"},
		{"part":"word/document.xml","kind":"complex","instruction":"TITLE","result":"9"},
		{"part":"word/header1.xml","kind":"simple","instruction":"PAGE","result":"1"}]}`)
}

func TestWordCLINeverFollowsExternalParts(t *testing.T) {
	fixture := wordFixture()
	delete(fixture, "word/header1.xml")
	fixture["word/_rels/document.xml.rels"] = `<Relationships><Relationship Id="header" Target="https://example.invalid/a.xml" TargetMode="External"/></Relationships>`
	doc := zipFixture(t, fixture)
	checkCLI(t, []string{"docx", "fields", doc}, 0, `[
		{"part":"word/document.xml","kind":"simple","instruction":"SEQ Table","result":"42"},
		{"part":"word/document.xml","kind":"complex","instruction":"TITLE","result":"9"}]`)
	checkCLI(t, []string{"docx", "read", doc}, 0, `{
		"blocks":[
			{"id":"p1","type":"paragraph","style":"Title","text":"Hello & world\t新\nnewmoved","comments":[{"commentId":"7"}]},
			{"id":"t1","type":"table","rows":[[{"text":"cell two","gridSpan":2,"vMerge":"restart"},{"text":"","vMerge":"continue"}]]},
			{"id":"p2","type":"paragraph","text":"42TITLE9","deletedParagraphMark":true}],
		"sections":[], "notes":[{"kind":"footnote","id":"2","text":"a note second paragraph"}],
		"comments":[{"id":"7","author":"Reviewer","initials":"R","date":null,"text":"Looks fine.","anchorsTo":"p1"}]}`)
}

func wordFixture() map[string]string {
	return map[string]string{
		"[Content_Types].xml":          `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"/>`,
		"word/document.xml":            `<w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><w:body><w:p><w:pPr><w:pStyle w:val="Title"/></w:pPr><w:r><w:t>Hello &amp; world</w:t><w:tab/><w:t>新</w:t><w:br/></w:r><w:ins w:author="Ana"><w:r><w:t>new</w:t></w:r></w:ins><w:del w:author="Ana"><w:r><w:delText>old</w:delText></w:r></w:del><w:moveFromRangeStart w:name="moved-range"/><w:moveFrom w:author="Lee"><w:r><w:delText>elsewhere</w:delText></w:r></w:moveFrom><w:moveFromRangeEnd/><w:moveTo w:author="Lee"><w:r><w:t>moved</w:t></w:r></w:moveTo><w:r><w:rPr><w:rPrChange/></w:rPr><w:commentReference w:id="7"/></w:r></w:p><w:tbl><w:tr><w:tc><w:tcPr><w:gridSpan w:val="2"/><w:vMerge w:val="restart"/></w:tcPr><w:p><w:r><w:t>cell</w:t></w:r></w:p><w:p><w:r><w:t>two</w:t></w:r></w:p></w:tc><w:tc><w:tcPr><w:vMerge/></w:tcPr><w:p/></w:tc></w:tr></w:tbl><w:p><w:pPr><w:rPr><w:del/></w:rPr></w:pPr><w:fldSimple w:instr="SEQ Table"><w:r><w:t>42</w:t></w:r></w:fldSimple><w:r><w:fldChar w:fldCharType="begin"/><w:instrText>TI</w:instrText><w:instrText>TLE</w:instrText><w:fldChar w:fldCharType="separate"/><w:t>9</w:t><w:fldChar w:fldCharType="end"/></w:r></w:p><w:sectPr><w:footerReference w:type="first" r:id="footer"/><w:headerReference w:type="default" r:id="header"/></w:sectPr></w:body></w:document>`,
		"word/_rels/document.xml.rels": `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="header" Target="header1.xml"/><Relationship Id="footer" Target="/word/footer1.xml"/></Relationships>`,
		"word/header1.xml":             `<w:hdr xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:p><w:r><w:t>Example header</w:t></w:r></w:p><w:p/><w:p><w:r><w:t xml:space="preserve">Page </w:t></w:r><w:fldSimple w:instr="PAGE"><w:r><w:t>1</w:t></w:r></w:fldSimple></w:p></w:hdr>`,
		"word/footer1.xml":             `<w:ftr xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:p><w:r><w:t>Example footer</w:t></w:r></w:p></w:ftr>`,
		"word/footnotes.xml":           `<w:footnotes xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:footnote w:id="-1"><w:p><w:r><w:t>separator</w:t></w:r></w:p></w:footnote><w:footnote w:id="2"><w:p><w:r><w:t>a note</w:t></w:r></w:p><w:p><w:r><w:t>second paragraph</w:t></w:r></w:p></w:footnote></w:footnotes>`,
		"word/comments.xml":            `<w:comments xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:comment w:id="7" w:author="Reviewer" w:initials="R"><w:p><w:r><w:t>Looks fine.</w:t></w:r></w:p></w:comment></w:comments>`,
	}
}
