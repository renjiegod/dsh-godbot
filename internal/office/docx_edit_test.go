package office

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestWordEditBatch(t *testing.T) {
	input := zipFixture(t, editableWordFixture())
	before, err := os.ReadFile(input)
	if err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(t.TempDir(), "edited.docx")
	operations := filepath.Join(t.TempDir(), "edit.json")
	err = os.WriteFile(operations, []byte(`[
{"replace":{"find":"(Old) greeting","with":"$1 & updated $$","regex":true}},
{"insert":{"after":"p1","like":"p1","text":"Added"}},
{"delete":{"paragraphs":["p2"]}},
{"set_cell":{"table":1,"row":1,"col":1,"text":" New cell "}},
{"set_field":{"match":"AUTHOR|PAGE","value":"2026"}},
{"replace":{"find":"never appears","with":"ignored","bodyOnly":true}}
]`), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	checkCLI(t, []string{"docx", "edit", input, "--ops", "@" + operations, "-o", output, "--json"}, 0,
		`{"ok":true,"data":{"file":`+strconv.Quote(output)+`,"changed":["word/document.xml","word/header1.xml"],"count":6}}`)
	pkg, close, err := openDocument(output)
	if err != nil {
		t.Fatal(err)
	}
	defer close.Close()
	text, err := readOfficeXMLPart(pkg.parts[wordMain])
	if err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{`<w:b/><w:color w:val="269900"/>`, `Old &amp; updated $`, `w:val="Title"`,
		`<w:tcW w:w="400"/>`, `<w:i/>`, `<w:keepNext/>`, `xml:space="preserve"> New cell `, `>2026</w:t>`,
		`<w:tab/>`, `<w:delText>hidden</w:delText>`} {
		if !strings.Contains(string(text), expected) {
			t.Errorf("did not preserve %q in %s", expected, text)
		}
	}
	if strings.Contains(string(text), ">Delete me<") || strings.Contains(string(text), ">Old cell<") {
		t.Fatalf("removed text remains: %s", text)
	}
	checkCLI(t, []string{"docx", "fields", output, "--json"}, 0,
		`{"ok":true,"data":[{"part":"word/document.xml","kind":"simple","instruction":"AUTHOR","result":"2026"},{"part":"word/document.xml","kind":"complex","instruction":"PAGE","result":"2026"}]}`)
	after, err := os.ReadFile(input)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("source changed: %v", err)
	}
	untouched, err := readOfficeXMLPart(pkg.parts["word/media/image1.bin"])
	if err != nil || !bytes.Equal(untouched, []byte{1, 127, 0}) {
		t.Fatalf("unrelated part changed: %v", err)
	}
}

func TestWordEditInvalidLastOperationDoesNotCommit(t *testing.T) {
	input := zipFixture(t, editableWordFixture())
	raw, err := os.ReadFile(input)
	if err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(t.TempDir(), "never.docx")
	ops := `[{"delete":{"paragraphs":["p2"]}},{"insert":{"before":"p2","text":"too late"}}]`
	for _, target := range [][]string{{"--in-place"}, {"-o", output}} {
		args := []string{"docx", "edit", input, "--ops", ops, "--json"}
		checkCLI(t, append(args, target...), 2, `{"ok":false,"error":{"code":"ops","message":"op 1 (insert): no block p2"}}`)
	}
	after, err := os.ReadFile(input)
	if err != nil || !bytes.Equal(after, raw) {
		t.Fatalf("failed operation changed the input: %v", err)
	}
	if _, err := os.Stat(output); !os.IsNotExist(err) {
		t.Fatalf("failed operation wrote output: %v", err)
	}
}

func TestWordEditAddsCommentRangesAndPackageParts(t *testing.T) {
	fixture := editableWordFixture()
	fixture[wordMain] = `<w:document xmlns:w="` + wordNamespace + `"><w:body>` +
		`<w:p><w:pPr><w:pStyle w:val="Title"/></w:pPr><w:hyperlink><w:r><w:rPr><w:b/></w:rPr><w:t>prefix 中文</w:t></w:r>` +
		`<w:r><w:rPr><w:i/></w:rPr><w:t>短语 suffix</w:t></w:r></w:hyperlink></w:p></w:body></w:document>`
	input := zipFixture(t, fixture)
	output := filepath.Join(t.TempDir(), "commented.docx")
	ops := `[{"comment":{"paragraph":"p1","anchor":"中文短语","text":"First comment"}},
{"comment":{"paragraph":"p1","text":"Whole paragraph","author":"Tester","initials":"T"}}]`
	checkCLI(t, []string{"docx", "edit", input, "-o", output, "--ops", ops, "--json"}, 0,
		`{"ok":true,"data":{"file":`+strconv.Quote(output)+`,"changed":["word/document.xml"],"count":2}}`)
	pkg, closer, err := openDocument(output)
	if err != nil {
		t.Fatal(err)
	}
	defer closer.Close()
	main, err := readOfficeXMLPart(pkg.parts[wordMain])
	if err != nil {
		t.Fatal(err)
	}
	s := string(main)
	for _, pair := range [][2]string{{"</w:pPr>", "commentRangeStart"}, {"prefix ", `w:id="1"`},
		{`w:id="1"`, "中文"}, {"中文", "短语"}, {"短语", "commentRangeEnd"}, {"commentRangeEnd", " suffix"}} {
		before := strings.Index(s, pair[0])
		if before < 0 || !strings.Contains(s[before+len(pair[0]):], pair[1]) {
			t.Fatalf("missing order %q before %q in %s", pair[0], pair[1], s)
		}
	}
	for part, fragment := range map[string]string{wordComments: "Whole paragraph", wordTypesPart: "wordprocessingml.comments+xml",
		wordRelsPart: `Target="comments.xml"`} {
		if pkg.parts[part] == nil {
			t.Fatalf("missing package part %s", part)
		}
		data, err := readOfficeXMLPart(pkg.parts[part])
		if err != nil || !strings.Contains(string(data), fragment) {
			t.Fatalf("missing %q in %s: %v", fragment, part, err)
		}
	}
	state, err := docxRead(pkg, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Comments) != 2 || *state.Comments[0].ID != "1" || *state.Comments[1].ID != "2" ||
		state.Comments[0].AnchorsTo != "p1" || state.Comments[1].AnchorsTo != "p1" ||
		*state.Comments[0].Author != "Bot" || *state.Comments[1].Author != "Tester" {
		t.Fatalf("comment IDs/anchors read back as %+v", state.Comments)
	}
	checkCLI(t, []string{"docx", "edit", output, "--in-place", "--ops",
		`[{"comment":{"paragraph":"p1","anchor":"中文版","text":"Must not commit"}}]`, "--json"}, 2,
		`{"ok":false,"error":{"code":"ops","message":"op 0 (comment): anchor \"中文版\" not found in p1"}}`)
}

func TestWordEditResolvesRevisionWrappersMarksAndProperties(t *testing.T) {
	fixture := editableWordFixture()
	fixture[wordMain] = `<w:document xmlns:w="` + wordNamespace + `"><w:body>` +
		`<w:p><w:pPr><w:rPr><w:del/></w:rPr></w:pPr><w:r><w:t>merge</w:t></w:r></w:p>` +
		`<w:p><w:pPr><w:pStyle w:val="New"/><w:sectPr/><w:pPrChange><w:pPr><w:pStyle w:val="Old"/></w:pPr></w:pPrChange></w:pPr>` +
		`<w:customXmlInsRangeStart/><w:ins><w:r><w:t>new</w:t></w:r></w:ins>` +
		`<w:del xmlns:aux="urn:fixture"><w:r><aux:hint/><w:delText xml:space="preserve"> previous </w:delText></w:r></w:del></w:p>` +
		`<w:tbl><w:tr><w:trPr><w:ins/></w:trPr><w:tc><w:p><w:r><w:t>new row</w:t></w:r></w:p></w:tc></w:tr>` +
		`<w:tr><w:trPr><w:del/></w:trPr><w:tc><w:p><w:r><w:t>old row</w:t></w:r></w:p></w:tc></w:tr>` +
		`<w:tr><w:tc><w:tcPr><w:cellDel/></w:tcPr><w:p/></w:tc><w:tc><w:p/></w:tc></w:tr></w:tbl>` +
		`</w:body></w:document>`
	input := zipFixture(t, fixture)
	for _, scenario := range []struct {
		operation, kept, removed, style string
	}{
		{"accept_changes", ">new row<", ">old row<", "New"},
		{"reject_changes", ">old row<", ">new row<", "Old"},
	} {
		t.Run(scenario.operation, func(t *testing.T) {
			output := filepath.Join(t.TempDir(), "revised.docx")
			ops := `[{"` + scenario.operation + `":true},{"` + scenario.operation + `":true}]`
			checkCLI(t, []string{"docx", "edit", input, "-o", output, "--ops", ops, "--json"}, 0,
				`{"ok":true,"data":{"file":`+strconv.Quote(output)+`,"changed":["word/document.xml"],"count":2}}`)
			pkg, closer, err := openDocument(output)
			if err != nil {
				t.Fatal(err)
			}
			defer closer.Close()
			data, err := readOfficeXMLPart(pkg.parts[wordMain])
			if err != nil {
				t.Fatal(err)
			}
			s := string(data)
			if !strings.Contains(s, scenario.kept) || strings.Contains(s, scenario.removed) ||
				!strings.Contains(s, `w:val="`+scenario.style+`"`) || strings.Contains(s, "<w:customXmlInsRangeStart") ||
				strings.Contains(s, "<w:pPrChange") || strings.Contains(s, "<w:del") || strings.Contains(s, "<w:ins") {
				t.Fatalf("revision output %s", data)
			}
			if scenario.operation == "reject_changes" && !strings.Contains(s, `<w:r xmlns:aux="urn:fixture"><aux:hint/><w:t xml:space="preserve"> previous </w:t>`) {
				t.Fatalf("deleted text or inherited namespace lost: %s", data)
			}
		})
	}
}

func editableWordFixture() map[string]string {
	return map[string]string{
		"[Content_Types].xml":   `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Default Extension="xml" ContentType="application/xml"/></Types>`,
		wordMain:                `<w:document xmlns:w="` + wordNamespace + `"><w:body><w:p><w:pPr><w:pStyle w:val="Title"/></w:pPr><w:r><w:rPr><w:b/><w:color w:val="269900"/></w:rPr><w:t>Old </w:t></w:r><w:r><w:t>greeting world</w:t><w:tab/><w:t>tail</w:t></w:r><w:del><w:r><w:delText>hidden</w:delText></w:r></w:del><w:fldSimple w:instr="AUTHOR"><w:r><w:t>Previous author</w:t></w:r></w:fldSimple></w:p><w:p><w:r><w:t>Delete me</w:t></w:r></w:p><w:tbl><w:tr><w:tc><w:tcPr><w:tcW w:w="400"/></w:tcPr><w:p><w:pPr><w:keepNext/></w:pPr><w:r><w:rPr><w:i/></w:rPr><w:t>Old cell</w:t></w:r></w:p><w:p><w:r><w:t>More cell text</w:t></w:r></w:p></w:tc></w:tr></w:tbl><w:p><w:r><w:fldChar w:fldCharType="begin"/></w:r><w:r><w:instrText>PAGE</w:instrText></w:r><w:r><w:fldChar w:fldCharType="separate"/></w:r><w:r><w:t>1</w:t><w:t>2</w:t></w:r><w:r><w:t>3</w:t></w:r><w:r><w:fldChar w:fldCharType="end"/></w:r></w:p></w:body></w:document>`,
		"word/header1.xml":      `<w:hdr xmlns:w="` + wordNamespace + `"><w:p><w:r><w:t>Old greeting</w:t></w:r></w:p></w:hdr>`,
		"word/media/image1.bin": string([]byte{1, 127, 0}),
	}
}
