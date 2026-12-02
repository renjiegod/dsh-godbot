package office

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"os"
	"path"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

type repairReport struct {
	checkReport
	Fixed []string `json:"fixed"`
}

func fixOffice(source string, opts options) (any, error) {
	target := opts.output
	if opts.inPlace {
		target = source
	}
	if target == "" {
		return nil, bad("usage", "an edit writes to -o <file> or --in-place")
	}
	info, err := os.Stat(source)
	if err != nil {
		return nil, err
	}
	pkg, input, err := openDocument(source)
	if err != nil {
		return nil, err
	}
	defer input.Close()
	updated, fixed, err := repairOfficePackage(pkg)
	if err != nil {
		return nil, err
	}
	remaining, err := inspectPackage(updated)
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		_, err = unpackOfficePackage(updated, target)
	} else {
		err = writeOfficeReplacement(target, updated)
	}
	if err != nil {
		return nil, err
	}
	if remaining.hasFindings() {
		return repairReport{checkReport: remaining, Fixed: fixed}, nil
	}
	return struct {
		Fixed []string `json:"fixed"`
		checkReport
	}{Fixed: fixed, checkReport: remaining}, nil
}

type repairPart struct {
	data  []byte
	root  *xmlOffsets
	edits []xmlWhitespaceEdit
}

func repairOfficePackage(pkg *documentPackage) (*documentPackage, []string, error) {
	parts := make(map[string]*repairPart)
	reserved := map[string]bool{}
	for _, name := range pkg.partNames {
		if !strings.HasSuffix(name, ".xml") && !strings.HasSuffix(name, ".rels") {
			continue
		}
		part := pkg.parts[name]
		if part.size > maxXMLBytes {
			continue
		}
		data, err := readOfficeXMLPart(part)
		if err != nil {
			return nil, nil, err
		}
		root, err := indexOfficeXML(data)
		if err != nil {
			continue // Keep malformed XML and report it in the final inspection.
		}
		parts[name] = &repairPart{data: data, root: root}
		if strings.HasPrefix(name, "word/") && strings.HasSuffix(name, ".xml") {
			root.each(func(node *xmlOffsets) {
				if node.tag() == "w:p" {
					reserved[repairAttr(node, word14Namespace, "paraId")] = true
				}
			})
		}
	}
	fixed := []string{}
	for _, name := range pkg.partNames {
		part := parts[name]
		if part != nil && part.repairTextAndDrawings() {
			fixed = append(fixed, name)
		}
	}
	for _, name := range pkg.partNames {
		part := parts[name]
		if part != nil && strings.HasPrefix(name, "word/") && strings.HasSuffix(name, ".xml") && part.repairParagraphs(reserved) {
			fixed = append(fixed, name)
		}
	}
	if err := repairOfficeRelationships(pkg, parts, &fixed); err != nil {
		return nil, nil, err
	}
	edits := make(map[string][]byte)
	for _, name := range pkg.partNames {
		if part := parts[name]; part != nil && len(part.edits) != 0 {
			data, err := applyOfficeXMLEdits(part.data, part.edits)
			if err != nil {
				return nil, nil, bad("xml", "%s: %v", name, err)
			}
			edits[name] = data
		}
	}
	return withOfficeEdits(pkg, edits), fixed, nil
}

func (part *repairPart) repairTextAndDrawings() bool {
	inUse := map[string]bool{}
	part.root.each(func(node *xmlOffsets) {
		switch node.tag() {
		case "w:t", "w:delText", "w:instrText":
			if repairAttr(node, xmlNamespace, "space") != "preserve" && needsOfficePreserve(part.data[node.start:node.end]) {
				part.setAttr(node, xmlNamespace, "space", "xml:space", "preserve")
			}
		case "p:cNvPr", "wp:docPr":
			inUse[node.attribute("id")] = true
		}
	})
	next := 2
	for _, tag := range []string{"p:cNvPr", "wp:docPr"} {
		seen := map[string]bool{}
		part.root.each(func(node *xmlOffsets) {
			if node.tag() != tag {
				return
			}
			id := node.attribute("id")
			if !hasRepairAttr(node, "", "id") || seen[id] {
				for inUse[strconv.Itoa(next)] {
					next++
				}
				id = strconv.Itoa(next)
				next++
				inUse[id] = true
				part.setAttr(node, "", "id", "id", id)
			}
			seen[id] = true
		})
	}
	return len(part.edits) > 0
}

func (part *repairPart) repairParagraphs(reserved map[string]bool) bool {
	start := len(part.edits)
	seen := map[string]bool{}
	next := 1
	part.root.each(func(node *xmlOffsets) {
		if node.tag() != "w:p" {
			return
		}
		id := repairAttr(node, word14Namespace, "paraId")
		if id == "" {
			return
		}
		if seen[id] || oversizedParagraphID(id) {
			for reserved[fmt.Sprintf("%08x", next)] || reserved[strconv.FormatInt(int64(next), 16)] {
				next++
			}
			id = fmt.Sprintf("%08x", next)
			next++
			reserved[id] = true
			part.setAttr(node, word14Namespace, "paraId", "", id)
		}
		seen[id] = true
	})
	return len(part.edits) != start
}

func needsOfficePreserve(data []byte) bool {
	decoder := xml.NewDecoder(bytes.NewReader(data))
	var first, last rune
	var seen bool
	for {
		token, err := decoder.Token()
		if err != nil {
			return err == io.EOF && seen && (unicode.IsSpace(first) || unicode.IsSpace(last))
		}
		text, ok := token.(xml.CharData)
		if !ok || len(text) == 0 {
			continue
		}
		if !seen {
			first, _ = utf8.DecodeRune(text)
			seen = true
		}
		last, _ = utf8.DecodeLastRune(text)
	}
}

func repairAttr(node *xmlOffsets, space, name string) string {
	for _, attr := range node.attrs {
		if attr.Name.Space == space && attr.Name.Local == name {
			return attr.Value
		}
	}
	return ""
}

func hasRepairAttr(node *xmlOffsets, space, name string) bool {
	for _, attr := range node.attrs {
		if attr.Name.Space == space && attr.Name.Local == name {
			return true
		}
	}
	return false
}

func (part *repairPart) setAttr(node *xmlOffsets, space, name, insertion, value string) {
	var encoded bytes.Buffer
	xml.EscapeText(&encoded, []byte(value))
	raw := part.data[:node.openEnd]
	offset := node.start + 1 + len(node.sourceTag(part.data))
	// The XML parser already validated attribute syntax and preserved source order.
	for _, attr := range node.attrs {
		offset += bytes.IndexFunc(raw[offset:], func(r rune) bool { return !unicode.IsSpace(r) })
		offset += bytes.IndexByte(raw[offset:], '=') + 1
		offset += bytes.IndexAny(raw[offset:], "'\"")
		from := offset + 1
		to := from + bytes.IndexByte(raw[from:], raw[offset])
		if attr.Name.Space == space && attr.Name.Local == name {
			part.edits = append(part.edits, xmlWhitespaceEdit{start: from, end: to, insert: encoded.String()})
			return
		}
		offset = to + 1
	}
	if insertion != "" {
		offset = node.openEnd - 1
		if raw[offset-1] == '/' {
			offset--
		}
		part.edits = append(part.edits, xmlWhitespaceEdit{start: offset, end: offset, insert: " " + insertion + "=\"" + encoded.String() + "\""})
	}
}

const repairManifest = "[Content_Types].xml"

func repairOfficeRelationships(pkg *documentPackage, parts map[string]*repairPart, fixed *[]string) error {
	manifest := parts[repairManifest]
	if manifest == nil {
		return bad("xml", "could not read %s", repairManifest)
	}
	content, err := pkg.xml(repairManifest)
	if err != nil {
		return err
	}
	types := readContentTypes(content)
	var missing []string
	for _, name := range pkg.partNames {
		part := parts[name]
		if part == nil || !strings.HasSuffix(name, ".rels") {
			continue
		}
		owner := checkRelationshipSource(name)
		relations := make(map[string]*xmlOffsets)
		var order []string
		for _, node := range part.root.children {
			if node.name.Local != "Relationship" {
				continue
			}
			id := node.attribute("Id")
			if previous := relations[id]; previous == nil {
				order = append(order, id)
			} else {
				part.edits = append(part.edits, xmlWhitespaceEdit{start: previous.start, end: previous.end})
			}
			relations[id] = node
		}
		for _, id := range order {
			node := relations[id]
			if node.attribute("TargetMode") == "External" {
				continue
			}
			target := checkTarget(owner, relationship{target: node.attribute("Target")})
			if pkg.parts[target] == nil {
				displayOwner := owner
				if owner == "" {
					displayOwner = "/"
				}
				if !hasRepairAttr(node, "", "Id") {
					id = "null"
				}
				missing = append(missing, displayOwner+"#"+id)
				part.edits = append(part.edits, xmlWhitespaceEdit{start: node.start, end: node.end})
				continue
			}
			expected := expectedOfficeType(pkg, path.Base(node.attribute("Type")))
			if current, _ := types.forPart(target); expected != "" && current != expected {
				setOfficeRepairType(&types, target, expected)
				*fixed = append(*fixed, target)
			}
		}
	}
	for _, name := range types.order {
		if pkg.parts[name] == nil {
			delete(types.overrides, name)
			*fixed = append(*fixed, "-"+name)
		}
	}
	for _, name := range pkg.partNames {
		if _, ok := types.forPart(name); !ok {
			if expected := knownRepairContentType(pkg, name); expected != "" {
				setOfficeRepairType(&types, name, expected)
				*fixed = append(*fixed, "+"+name)
			}
		}
	}
	*fixed = append(*fixed, missing...)
	manifest.replaceOverrides(types)
	return nil
}

func setOfficeRepairType(types *packageContentTypes, target, expected string) {
	if _, exists := types.overrides[target]; !exists {
		types.order = append(types.order, target)
	}
	types.overrides[target] = expected
}

func (part *repairPart) replaceOverrides(types packageContentTypes) {
	present := map[string]bool{}
	for _, node := range part.root.children {
		if node.name.Local != "Override" {
			continue
		}
		name := strings.TrimPrefix(node.attribute("PartName"), "/")
		value, keep := types.overrides[name]
		if !keep {
			part.edits = append(part.edits, xmlWhitespaceEdit{start: node.start, end: node.end})
		} else if node.attribute("ContentType") != value {
			part.setAttr(node, "", "ContentType", "ContentType", value)
		}
		present[name] = true
	}
	var added bytes.Buffer
	var prefix string
	tag := string(part.root.sourceTag(part.data))
	if index := strings.IndexByte(tag, ':'); index >= 0 {
		prefix = tag[:index+1]
	}
	for _, name := range types.order {
		if !present[name] && types.overrides[name] != "" {
			added.WriteString("<" + prefix + `Override PartName="/`)
			xml.EscapeText(&added, []byte(name))
			added.WriteString(`" ContentType="`)
			xml.EscapeText(&added, []byte(types.overrides[name]))
			added.WriteString(`"/>`)
		}
	}
	if added.Len() != 0 {
		offset := part.root.closeAt
		end, content := offset, added.String()
		if part.root.end == part.root.openEnd {
			offset -= 2
			end = part.root.openEnd
			content = ">" + content + "</" + tag + ">"
		}
		part.edits = append(part.edits, xmlWhitespaceEdit{start: offset, end: end, insert: content})
	}
}

var repairNumberedTypes = []struct {
	match *regexp.Regexp
	kind  string
}{
	{regexp.MustCompile(`^word/header[0-9]+\.xml$`), "header"},
	{regexp.MustCompile(`^word/footer[0-9]+\.xml$`), "footer"},
	{knownSlidePart, "slide"},
	{regexp.MustCompile(`^ppt/slideLayouts/slideLayout[0-9]+\.xml$`), "slideLayout"},
	{regexp.MustCompile(`^ppt/slideMasters/slideMaster[0-9]+\.xml$`), "slideMaster"},
	{regexp.MustCompile(`^ppt/notesSlides/notesSlide[0-9]+\.xml$`), "notesSlide"},
	{regexp.MustCompile(`^ppt/notesMasters/notesMaster[0-9]+\.xml$`), "notesMaster"},
	{regexp.MustCompile(`^(ppt|xl)/theme/theme[0-9]+\.xml$`), "theme"},
	{regexp.MustCompile(`^xl/worksheets/sheet[0-9]+\.xml$`), "worksheet"},
}

func knownRepairContentType(pkg *documentPackage, name string) string {
	switch name {
	case wordMain:
		return officeContentType + "wordprocessingml.document.main+xml"
	case presentationMain:
		return officeContentType + "presentationml.presentation.main+xml"
	case workbookPart:
		return officeContentType + "spreadsheetml.sheet.main+xml"
	case "word/styles.xml":
		return officeContentType + "wordprocessingml.styles+xml"
	case "xl/styles.xml":
		return officeContentType + "spreadsheetml.styles+xml"
	case "docProps/core.xml":
		return expectedOfficeType(pkg, "coreProperties")
	case "docProps/app.xml":
		return expectedOfficeType(pkg, "extendedProperties")
	case "word/numbering.xml", "word/settings.xml", "word/comments.xml", "word/footnotes.xml",
		"word/endnotes.xml", "word/fontTable.xml", "xl/sharedStrings.xml":
		return expectedOfficeType(pkg, strings.TrimSuffix(path.Base(name), ".xml"))
	}
	for _, pattern := range repairNumberedTypes {
		if pattern.match.MatchString(name) {
			return expectedOfficeType(pkg, pattern.kind)
		}
	}
	return ""
}
