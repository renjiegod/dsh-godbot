package office

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestSpreadsheetCLIResults(t *testing.T) {
	fixture := fixtureWorkbook()
	file := zipFixture(t, fixture)
	for _, test := range []struct {
		args []string
		want string
	}{
		{
			[]string{"xlsx", "inventory", file, "--json"},
			`{"ok":true,"data":{"sheets":[
				{"name":"Data","state":"visible","part":"xl/worksheets/sheet1.xml","dimension":"A1:H1","cells":8,"formulas":3,"merged":1,"tables":1,"drawings":2,
				 "errors":[{"cell":"D1","value":"#DIV/0!","formula":"1/0"}],"uncachedFormulas":1},
				{"name":"Empty","state":"hidden","part":"xl/worksheets/empty.xml","cells":0,"formulas":0,"merged":0,"tables":0,"drawings":0,"errors":[]},
				{"name":"Missing","state":"veryHidden","part":"xl/worksheets/missing.xml","missing":true},
				{"name":"No relationship","state":"visible","missing":true}
			],"definedNames":[{"name":"Scope","scope":"0","value":"Data!A1"},{"name":"Global","scope":null,"value":"A1<A2"}]}}`,
		},
		{
			[]string{"--json", "xlsx", "read", file, "--sheet=Data"},
			`{"ok":true,"data":{"sheet":"Data","rows":[{"row":1,"cells":{
				"A1":{"v":"two & three"},"B1":{"v":false},"C1":{"v":"leading white space"},
				"D1":{"v":"#DIV/0!","f":"1/0"},"E1":{"v":"1904-01-02T12:00:00"},
				"F1":{"f":"RECALCULATE()"},"G1":{"v":"16","f":"2*8"},"H1":{"v":"1904-01-03"}
			}}]}}`,
		},
		{
			[]string{"xlsx", "read", "--sheet", "Data", "--range", "D1:E1", file},
			`{"sheet":"Data","range":"D1:E1","rows":[{"row":1,"cells":{
				"D1":{"v":"#DIV/0!","f":"1/0"},"E1":{"v":"1904-01-02T12:00:00"}
			}}]}`,
		},
		{
			[]string{"xlsx", "read", file, "--sheet", "Empty"},
			`{"sheet":"Empty","rows":[]}`,
		},
	} {
		checkCLI(t, test.args, 0, test.want)
	}
	checkCLI(t, []string{"xlsx", "read", file, "--sheet", "Unknown", "--json"}, 2,
		`{"ok":false,"error":{"code":"args","message":"no sheet named Unknown"}}`)
	checkCLI(t, []string{"xlsx", "read", file, "--sheet", "Missing", "--json"}, 2,
		`{"ok":false,"error":{"code":"args","message":"sheet part xl/worksheets/missing.xml missing"}}`)
	checkCLI(t, []string{"xlsx", "read", file, "--json"}, 2,
		`{"ok":false,"error":{"code":"usage","message":"xlsx read needs --sheet <name>"}}`)
	checkCLI(t, []string{"xlsx", "read", file, "--sheet", "Data", "--range", "ZZZZ900000000:1", "--json"}, 2,
		`{"ok":false,"error":{"code":"args","message":"invalid range ZZZZ900000000:1"}}`)
}

func TestSpreadsheetArchiveAndXMLLimits(t *testing.T) {
	for _, test := range []struct {
		name string
		data string
		code string
	}{
		{"../outside.xml", "<outside/>", "zip"},
		{"win\\escape.xml", "<outside/>", "zip"},
		{"xl/workbook.xml", "<!DOCTYPE workbook [<!ENTITY fixture 'text'>]><workbook>&fixture;</workbook>", "xml"},
		{"xl/workbook.xml", "<workbook/><workbook/>", "xml"},
		{"xl/workbook.xml", "<workbook><sheets></workbook>", "xml"},
		{"xl/workbook.xml", strings.Repeat("<a>", maxXMLDepth+1) + strings.Repeat("</a>", maxXMLDepth+1), "xml"},
	} {
		t.Run(test.name+"/"+test.code, func(t *testing.T) {
			fixture := fixtureWorkbook()
			fixture[test.name] = test.data
			checkFailureCode(t, zipFixture(t, fixture), test.code)
		})
	}
	file := zipFixture(t, fixtureWorkbook())
	archive, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	centralOffset := int(binary.LittleEndian.Uint32(archive[len(archive)-6:]))
	// Inflate metadata for the first member without expanding attacker-controlled data.
	binary.LittleEndian.PutUint32(archive[centralOffset+24:], maxPackageBytes+1)
	if err := os.WriteFile(file, archive, 0o600); err != nil {
		t.Fatal(err)
	}
	checkFailureCode(t, file, "zip")
}

func checkFailureCode(t *testing.T, file string, want string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	status := Main([]string{"xlsx", "inventory", file, "--json"}, &stdout, &stderr)
	var result struct {
		OK    bool
		Error failure
	}
	if err := json.Unmarshal(stdout.Bytes(), &result); err != nil || result.OK ||
		status != 2 || result.Error.Code != want || stderr.Len() != 0 {
		t.Fatalf("status %d, output %s, stderr %s, decode %v", status, &stdout, &stderr, err)
	}
}

func checkCLI(t *testing.T, args []string, wantCode int, want string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	status := Main(args, &stdout, &stderr)
	var actual, expected any
	if err := json.Unmarshal([]byte(want), &expected); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(stdout.Bytes(), &actual); err != nil || !reflect.DeepEqual(actual, expected) ||
		status != wantCode || stderr.Len() != 0 {
		t.Fatalf("status %d, output %s, stderr %s, decode %v", status, &stdout, &stderr, err)
	}
}

func zipFixture(t *testing.T, parts map[string]string) string {
	t.Helper()
	var archive bytes.Buffer
	zipper := zip.NewWriter(&archive)
	names := make([]string, 0, len(parts))
	for name := range parts {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		data := parts[name]
		entry, err := zipper.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := entry.Write([]byte(data)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zipper.Close(); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "synthetic.xlsx")
	if err := os.WriteFile(file, archive.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

func fixtureWorkbook() map[string]string {
	return map[string]string{
		"[Content_Types].xml": `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"/>`,
		"xl/workbook.xml": `<workbook xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships">
			<workbookPr date1904="true"/><sheets><sheet r:id="r1" name="Data"/><sheet r:id="r2" name="Empty" state="hidden"/>
			<sheet r:id="r3" name="Missing" state="veryHidden"/><sheet name="No relationship"/></sheets>
			<definedNames><definedName name="Scope" localSheetId="0">Data!A1</definedName><definedName name="Global">A1&lt;A2</definedName></definedNames>
		</workbook>`,
		"xl/_rels/workbook.xml.rels": `<Relationships>
			<Relationship Id="r1" Target="worksheets/sheet1.xml" Type="workbook/worksheet"/>
			<Relationship Id="r2" Target="/xl/worksheets/empty.xml" Type="workbook/worksheet"/>
			<Relationship Id="r3" Target="worksheets/missing.xml" Type="workbook/worksheet"/>
		</Relationships>`,
		"xl/worksheets/sheet1.xml": `<worksheet>
			<dimension ref="A1:H1"/><sheetData><row r="1">
			<c r="A1" t="s"><v>0</v></c><c r="B1" t="b"><v>0</v></c>
			<c r="C1" t="inlineStr"><is><t xml:space="preserve">leading </t><r><t>white space</t></r></is></c>
			<c r="D1" t="e"><f>1/0</f><v>#DIV/0!</v></c><c r="E1" s="1"><v>1.5</v></c>
			<c r="F1"><f>RECALCULATE()</f></c><c r="G1"><f>2*8</f><v>16</v></c><c r="H1" s="2"><v>2</v></c>
			</row></sheetData><mergeCells><mergeCell ref="A2:B2"/></mergeCells>
		</worksheet>`,
		"xl/worksheets/empty.xml": `<worksheet/>`,
		"xl/worksheets/_rels/sheet1.xml.rels": `<Relationships>
			<Relationship Id="table" Target="../tables/table1.xml" Type="office/table"/>
			<Relationship Id="drawing" Target="../drawings/drawing1.xml" Type="office/drawing"/>
			<Relationship Id="chart" Target="../charts/chart1.xml" Type="office/chart"/>
		</Relationships>`,
		"xl/styles.xml": `<styleSheet><numFmts><numFmt numFmtId="200" formatCode="[&gt;=2]mm/dd/yyyy;0"/></numFmts>
			<cellXfs><xf numFmtId="0"/><xf numFmtId="14"/><xf numFmtId="200"/></cellXfs></styleSheet>`,
		"xl/sharedStrings.xml": `<sst><si><t>two &amp; </t><r><t>three</t></r></si></sst>`,
	}
}
