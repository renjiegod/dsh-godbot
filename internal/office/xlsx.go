package office

import "strings"

const workbookPart = "xl/workbook.xml"

const (
	relationshipNamespace       = "http://schemas.openxmlformats.org/officeDocument/2006/relationships"
	strictRelationshipNamespace = "http://purl.oclc.org/ooxml/officeDocument/relationships"
)

type workbookSheet struct {
	Name  *string `json:"name"`
	State string  `json:"state"`
	Part  string  `json:"part,omitempty"`
}

type missingSheet struct {
	workbookSheet
	Missing bool `json:"missing"`
}

type inventorySheet struct {
	workbookSheet
	Dimension        *string     `json:"dimension,omitempty"`
	Cells            int         `json:"cells"`
	Formulas         int         `json:"formulas"`
	Merged           int         `json:"merged"`
	Tables           int         `json:"tables"`
	Drawings         int         `json:"drawings"`
	Errors           []errorCell `json:"errors"`
	UncachedFormulas int         `json:"uncachedFormulas,omitempty"`
}

type errorCell struct {
	Cell    *string `json:"cell"`
	Value   *string `json:"value,omitempty"`
	Formula *string `json:"formula,omitempty"`
}

type workbookName struct {
	Name  *string `json:"name"`
	Scope *string `json:"scope"`
	Value *string `json:"value"`
}

type workbookInventory struct {
	Sheets       []any          `json:"sheets"`
	DefinedNames []workbookName `json:"definedNames"`
}

type workbook struct {
	pkg    *spreadsheetPackage
	xml    *element
	sheets []workbookSheet
}

func loadWorkbook(pkg *spreadsheetPackage) (*workbook, error) {
	doc, err := pkg.xml(workbookPart)
	if err != nil {
		return nil, err
	}
	if doc.name != "workbook" {
		return nil, bad("package", "%s does not contain a workbook", workbookPart)
	}
	rels, err := pkg.relationships(workbookPart)
	if err != nil {
		return nil, err
	}
	book := &workbook{pkg: pkg, xml: doc}
	sheets := doc.first("sheets")
	if sheets == nil {
		sheets = doc
	}
	for _, entry := range sheets.children("sheet") {
		sheet := workbookSheet{Name: entry.attribute("", "name"), State: "visible"}
		if state := entry.attribute("", "state"); state != nil {
			sheet.State = *state
		}
		id := entry.attribute(relationshipNamespace, "id")
		if id == nil {
			id = entry.attribute(strictRelationshipNamespace, "id")
		}
		if id != nil {
			sheet.Part, err = followPart(workbookPart, rels[*id])
			if err != nil {
				return nil, err
			}
		}
		book.sheets = append(book.sheets, sheet)
	}
	return book, nil
}

func (book *workbook) inventory() (workbookInventory, error) {
	result := workbookInventory{Sheets: []any{}, DefinedNames: []workbookName{}}
	for _, name := range book.xml.first("definedNames").children("definedName") {
		result.DefinedNames = append(result.DefinedNames, workbookName{
			Name: name.attribute("", "name"), Scope: name.attribute("", "localSheetId"), Value: name.text(),
		})
	}
	for _, sheet := range book.sheets {
		if book.pkg.parts[sheet.Part] == nil {
			result.Sheets = append(result.Sheets, missingSheet{workbookSheet: sheet, Missing: true})
			continue
		}
		entries, err := book.inventorySheet(sheet)
		if err != nil {
			return workbookInventory{}, err
		}
		result.Sheets = append(result.Sheets, entries)
	}
	return result, nil
}

func (book *workbook) inventorySheet(sheet workbookSheet) (inventorySheet, error) {
	doc, err := book.pkg.xml(sheet.Part)
	if err != nil {
		return inventorySheet{}, err
	}
	entry := inventorySheet{workbookSheet: sheet, Errors: []errorCell{}}
	if dimension := doc.first("dimension"); dimension != nil {
		entry.Dimension = dimension.attribute("", "ref")
	}
	doc.each("c", func(c *element) {
		entry.Cells++
		formula, value := c.first("f"), c.first("v")
		if formula != nil {
			entry.Formulas++
			if value == nil {
				entry.UncachedFormulas++
			}
		}
		if c.value("t") == "e" {
			entry.Errors = append(entry.Errors, errorCell{
				Cell: c.attribute("", "r"), Value: value.text(), Formula: formula.text(),
			})
		}
	})
	entry.Merged = len(doc.first("mergeCells").children("mergeCell"))
	rels, err := book.pkg.relationships(sheet.Part)
	if err != nil {
		return inventorySheet{}, err
	}
	for _, rel := range rels {
		switch {
		case strings.HasSuffix(rel.kind, "/table"):
			entry.Tables++
		case strings.HasSuffix(rel.kind, "/chart"), strings.HasSuffix(rel.kind, "/drawing"):
			entry.Drawings++
		}
	}
	return entry, nil
}
