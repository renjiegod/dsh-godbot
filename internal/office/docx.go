package office

import (
	"encoding/json"
	"math"
	"regexp"
	"strconv"
	"strings"
)

const (
	wordMain          = "word/document.xml"
	wordComments      = "word/comments.xml"
	wordNamespace     = "http://schemas.openxmlformats.org/wordprocessingml/2006/main"
	strictWord        = "http://purl.oclc.org/ooxml/wordprocessingml/main"
	wordRelationships = "http://schemas.openxmlformats.org/officeDocument/2006/relationships"
	strictWordRels    = "http://purl.oclc.org/ooxml/officeDocument/relationships"
)

var wordChanges = map[string]string{"ins": "+", "del": "-", "moveFrom": "<", "moveTo": ">"}

var wordSectionPart = regexp.MustCompile(`^word/(header|footer)[0-9]+\.xml$`)

type docxReading struct {
	Blocks   []any         `json:"blocks"`
	Sections []docxSection `json:"sections"`
	Notes    []docxNote    `json:"notes"`
	Comments []docxComment `json:"comments"`
}

type docxParagraph struct {
	ID                   string              `json:"id"`
	Type                 string              `json:"type"`
	Style                *string             `json:"style,omitempty"`
	Text                 string              `json:"text"`
	Comments             []docxCommentAnchor `json:"comments,omitempty"`
	DeletedParagraphMark bool                `json:"deletedParagraphMark,omitempty"`
}

type docxTable struct {
	ID   string       `json:"id"`
	Type string       `json:"type"`
	Rows [][]docxCell `json:"rows"`
}

type docxCell struct {
	Text     string  `json:"text"`
	GridSpan any     `json:"gridSpan,omitempty"`
	VMerge   *string `json:"vMerge,omitempty"`
}

type docxSection struct {
	Kind string  `json:"kind"`
	Type *string `json:"type"`
	Part string  `json:"part"`
	Text string  `json:"text"`
}

type docxNote struct {
	Kind string  `json:"kind"`
	ID   *string `json:"id"`
	Text string  `json:"text"`
}

type docxCommentAnchor struct {
	ID *string `json:"commentId"`
}

type docxComment struct {
	ID        *string `json:"id"`
	Author    *string `json:"author"`
	Initials  *string `json:"initials"`
	Date      *string `json:"date"`
	Text      string  `json:"text"`
	AnchorsTo string  `json:"anchorsTo,omitempty"`
}

func docxRead(pkg *documentPackage, changes bool) (docxReading, error) {
	doc, err := pkg.xml(wordMain)
	if err != nil {
		return docxReading{}, err
	}
	out := docxReading{Blocks: []any{}, Sections: []docxSection{}, Notes: []docxNote{}, Comments: []docxComment{}}
	body := firstWord(doc, "body")
	paragraphIDs := make(map[*element]string)
	paragraphComments := make(map[*element][]docxCommentAnchor)
	anchors := make(map[string]string)
	for _, node := range body.children("p") {
		if node.isWord("p") {
			paragraphIDs[node] = "p" + strconv.Itoa(len(paragraphIDs)+1)
		}
	}
	if pkg.parts[wordComments] != nil {
		var index func(*element, *element)
		index = func(node, paragraph *element) {
			switch {
			case node.isWord("p"):
				paragraph = node
			case node.isWord("commentReference") && paragraphIDs[paragraph] != "":
				id := node.wordAttr("id")
				paragraphComments[paragraph] = append(paragraphComments[paragraph], docxCommentAnchor{ID: id})
				anchors[stringOr(id, "")] = paragraphIDs[paragraph]
			}
			for _, child := range node.children("") {
				index(child, paragraph)
			}
		}
		index(doc, nil)
		comments, err := pkg.xml(wordComments)
		if err != nil {
			return docxReading{}, err
		}
		for _, node := range wordElements(comments, "comment") {
			id := node.wordAttr("id")
			out.Comments = append(out.Comments, docxComment{
				ID: id, Author: node.wordAttr("author"), Initials: node.wordAttr("initials"), Date: node.wordAttr("date"),
				Text: paragraphText(node, changes, " ", false), AnchorsTo: anchors[stringOr(id, "")],
			})
		}
	}
	tables := 0
	for _, node := range body.children("") {
		switch {
		case node.isWord("p"):
			pPr := firstWord(node, "pPr")
			deleted := pPr != nil && firstWord(wordFallback(firstWord(pPr, "rPr"), pPr), "del") != nil
			style := firstWord(wordFallback(pPr, node), "pStyle").wordAttr("val")
			out.Blocks = append(out.Blocks, docxParagraph{
				ID: paragraphIDs[node], Type: "paragraph", Style: style, Text: docxText(node, changes, true),
				Comments: paragraphComments[node], DeletedParagraphMark: deleted,
			})
		case node.isWord("tbl"):
			tables++
			out.Blocks = append(out.Blocks, docxTable{
				ID: "t" + strconv.Itoa(tables), Type: "table", Rows: docxRows(node, changes),
			})
		}
	}
	rels, err := pkg.relationships(wordMain)
	if err != nil {
		return docxReading{}, err
	}
	for _, kind := range []string{"header", "footer"} {
		for _, node := range wordElements(doc, kind+"Reference") {
			id := node.attribute(wordRelationships, "id")
			if id == nil {
				id = node.attribute(strictWordRels, "id")
			}
			target, err := followPart(wordMain, rels[stringOr(id, "")])
			if err != nil {
				return docxReading{}, err
			}
			if target == "" {
				continue
			}
			part, err := pkg.xml(target)
			if err != nil {
				return docxReading{}, err
			}
			out.Sections = append(out.Sections, docxSection{
				Kind: kind, Type: node.wordAttr("type"), Part: target, Text: paragraphText(part, changes, "\n", true),
			})
		}
	}
	for _, kind := range []string{"footnote", "endnote"} {
		name := "word/" + kind + "s.xml"
		if pkg.parts[name] == nil {
			continue
		}
		part, err := pkg.xml(name)
		if err != nil {
			return docxReading{}, err
		}
		for _, node := range wordElements(part, kind) {
			id := node.wordAttr("id")
			if value := stringOr(id, ""); value != "-1" && value != "0" {
				out.Notes = append(out.Notes, docxNote{Kind: kind, ID: id, Text: paragraphText(node, changes, " ", false)})
			}
		}
	}
	return out, nil
}

func docxRows(table *element, changes bool) [][]docxCell {
	rows := [][]docxCell{}
	for _, row := range table.children("tr") {
		if !row.isWord("tr") {
			continue
		}
		cells := []docxCell{}
		for _, cell := range row.children("tc") {
			if !cell.isWord("tc") {
				continue
			}
			properties := wordFallback(firstWord(cell, "tcPr"), cell)
			entry := docxCell{Text: paragraphText(cell, changes, " ", false)}
			if span := stringOr(firstWord(properties, "gridSpan").wordAttr("val"), ""); span != "" {
				number := spreadsheetNumber(span)
				if math.IsNaN(number) || math.IsInf(number, 0) {
					entry.GridSpan = json.RawMessage("null")
				} else {
					entry.GridSpan = number
				}
			}
			if merge := firstWord(properties, "vMerge"); merge != nil {
				value := stringOr(merge.wordAttr("val"), "continue")
				entry.VMerge = &value
			}
			cells = append(cells, entry)
		}
		rows = append(rows, cells)
	}
	return rows
}

func paragraphText(node *element, changes bool, separator string, skipEmpty bool) string {
	var texts []string
	for _, paragraph := range wordElements(node, "p") {
		text := docxText(paragraph, changes, true)
		if !skipEmpty || text != "" {
			texts = append(texts, text)
		}
	}
	return strings.Join(texts, separator)
}

func docxText(root *element, changes, breaks bool) string {
	var out strings.Builder
	var walk func(*element, bool)
	walk = func(node *element, inRun bool) {
		var end string
		if node.isWord(node.name) {
			switch node.name {
			case "tab", "br", "cr":
				if breaks {
					if inRun {
						if node.name == "tab" {
							out.WriteByte('\t')
						} else {
							out.WriteByte('\n')
						}
					}
					return
				}
			case "ins", "del", "moveFrom", "moveTo":
				if changes {
					marker := wordChanges[node.name]
					out.WriteString("{" + marker)
					end = " (" + stringOr(node.wordAttr("author"), "") + ")" + marker + "}"
				} else if node.name == "del" || node.name == "moveFrom" {
					return
				}
			case "rPrChange", "pPrChange":
				if changes {
					out.WriteString("{~fmt~}")
					return
				}
			case "moveFromRangeStart", "moveToRangeStart":
				if changes {
					marker := "<"
					if node.name == "moveToRangeStart" {
						marker = ">"
					}
					out.WriteString("{" + marker + "move " + stringOr(node.wordAttr("name"), "") + ">")
					return
				}
			case "moveFromRangeEnd", "moveToRangeEnd":
				if changes {
					out.WriteString("{end}")
					return
				}
			}
		}
		for _, item := range node.content {
			if item.child != nil {
				walk(item.child, node.isWord("r"))
			} else {
				out.WriteString(item.text)
			}
		}
		out.WriteString(end)
	}
	walk(root, false)
	return out.String()
}

type docxField struct {
	Part        string `json:"part"`
	Kind        string `json:"kind"`
	Instruction string `json:"instruction"`
	Result      string `json:"result"`
}

func docxFields(pkg *documentPackage) ([]docxField, error) {
	fields := []docxField{}
	for _, name := range pkg.partNames {
		if name != wordMain && name != wordComments && name != "word/footnotes.xml" &&
			name != "word/endnotes.xml" && !wordSectionPart.MatchString(name) {
			continue
		}
		part, err := pkg.xml(name)
		if err != nil {
			return nil, err
		}
		for _, node := range wordElements(part, "fldSimple") {
			fields = append(fields, docxField{
				Part: name, Kind: "simple", Instruction: stringOr(node.wordAttr("instr"), ""), Result: docxText(node, false, false),
			})
		}
		var current *docxField
		var instruction, result strings.Builder
		var inResult bool
		flush := func() {
			if current != nil {
				current.Instruction, current.Result = instruction.String(), result.String()
				fields = append(fields, *current)
				current = nil
				instruction.Reset()
				result.Reset()
				inResult = false
			}
		}
		for _, paragraph := range wordElements(part, "p") {
			for _, node := range wordElements(paragraph, "") {
				switch node.name {
				case "fldChar":
					switch stringOr(node.wordAttr("fldCharType"), "") {
					case "begin":
						flush()
						current = &docxField{Part: name, Kind: "complex"}
					case "separate":
						inResult = current != nil
					case "end":
						flush()
					}
				case "instrText":
					if current != nil && !inResult {
						node.appendText(&instruction)
					}
				case "t", "delText":
					if inResult {
						node.appendText(&result)
					}
				}
			}
		}
		flush()
	}
	return fields, nil
}

func (node *element) isWord(name string) bool {
	return node != nil && node.name == name && (node.space == wordNamespace || node.space == strictWord)
}

func (node *element) wordAttr(name string) *string {
	if node == nil {
		return nil
	}
	if value := node.attribute(wordNamespace, name); value != nil {
		return value
	}
	return node.attribute(strictWord, name)
}

func wordFallback(node, fallback *element) *element {
	if node != nil {
		return node
	}
	return fallback
}

func firstWord(root *element, name string) *element {
	if root.isWord(name) {
		return root
	}
	for _, child := range root.children("") {
		if found := firstWord(child, name); found != nil {
			return found
		}
	}
	return nil
}

func wordElements(root *element, name string) []*element {
	var out []*element
	root.each(name, func(node *element) {
		if node.isWord(node.name) {
			out = append(out, node)
		}
	})
	return out
}

func stringOr(value *string, fallback string) string {
	if value != nil {
		return *value
	}
	return fallback
}
