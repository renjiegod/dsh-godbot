package office

import (
	"math"
	"strconv"
	"strings"
	"unicode/utf16"
)

const (
	wordDrawingNamespace       = "http://schemas.openxmlformats.org/drawingml/2006/wordprocessingDrawing"
	strictWordDrawingNamespace = "http://purl.oclc.org/ooxml/drawingml/wordprocessingDrawing"
	word14Namespace            = "http://schemas.microsoft.com/office/word/2010/wordml"
	xmlNamespace               = "http://www.w3.org/XML/1998/namespace"
)

func checkPresentationRules(docs map[string]*element, names []string, rels map[string]packageRelationships, out *checkReport) {
	for _, name := range names {
		doc := docs[name]
		if doc == nil {
			continue
		}
		if knownSlidePart.MatchString(name) {
			seen := map[string]bool{}
			doc.each("cNvPr", func(node *element) {
				if slideElement(node, 'p', "cNvPr") {
					checkUniqueID(seen, node.attribute("", "id"), "p:cNvPr", "id", name, "duplicate-shape-id", out)
				}
			})
		}
		if name != presentationMain {
			continue
		}
		list := orXML(firstSlideElement(doc, 'p', "sldIdLst"), doc)
		var ids []string
		for _, node := range list.children("sldId") {
			if !slideElement(node, 'p', "sldId") {
				continue
			}
			rawID := node.attribute("", "id")
			id := stringOr(rawID, "null")
			ids = append(ids, id)
			number := numericAttribute(node, "id")
			if math.IsNaN(number) || math.IsInf(number, 0) || number < 256 || number != math.Trunc(number) {
				out.add("invalid-slide-id", name, "p:sldId id %s must be an integer ≥ 256", id)
			}
			reference := stringOr(node.relationshipAttr("id"), "null")
			rel, exists := rels[name].byID[reference]
			if !exists {
				out.add("unknown-rel-ref", name, "p:sldId r:id=\"%s\" has no relationship", reference)
				continue
			}
			if target := checkTarget(name, rel); !knownSlidePart.MatchString(target) {
				out.add("sldid-not-slide", name, "p:sldId %s → %s, not a slide part", reference, target)
			}
		}
		seen := map[string]bool{}
		for _, id := range ids {
			if seen[id] {
				out.add("duplicate-slide-id", name, "p:sldId id %s used twice", id)
			}
			seen[id] = true
		}
	}
}

func checkWordRules(docs map[string]*element, names []string, out *checkReport) {
	for _, name := range names {
		doc := docs[name]
		if doc == nil || (name != wordMain && name != wordComments && name != "word/footnotes.xml" &&
			name != "word/endnotes.xml" && !wordSectionPart.MatchString(name)) {
			continue
		}
		drawingIDs := map[string]bool{}
		doc.each("docPr", func(node *element) {
			if node.space == wordDrawingNamespace || node.space == strictWordDrawingNamespace {
				checkUniqueID(drawingIDs, node.attribute("", "id"), "wp:docPr", "id", name, "duplicate-docpr-id", out)
			}
		})
		paragraphs := wordElements(doc, "p")
		paragraphIDs := map[string]bool{}
		for _, paragraph := range paragraphs {
			if id := paragraph.attribute(word14Namespace, "paraId"); id != nil && *id != "" {
				checkUniqueID(paragraphIDs, id, "w:p", "null", name, "duplicate-paraid", out)
			}
		}
		for _, paragraph := range paragraphs {
			if id := stringOr(paragraph.attribute(word14Namespace, "paraId"), ""); oversizedParagraphID(id) {
				out.add("invalid-paraid", name, "w14:paraId %s ≥ 0x80000000", id)
			}
		}
		for _, tag := range []string{"t", "delText", "instrText"} {
			for _, node := range wordElements(doc, tag) {
				value := *node.text()
				if value != strings.TrimSpace(value) && stringOr(node.attribute(xmlNamespace, "space"), "") != "preserve" {
					out.add("missing-xml-space", name, "w:%s \"%s…\" needs xml:space=\"preserve\"", tag, strings.TrimSpace(clipUTF16(value, 30)))
				}
			}
		}
		if name == wordMain {
			checkWordComments(doc, docs[wordComments], out)
		}
	}
}

func checkUniqueID(seen map[string]bool, value *string, tag, attribute, part, rule string, out *checkReport) {
	if value == nil {
		return
	}
	if seen[*value] {
		out.add(rule, part, "%s @%s=%s duplicated", tag, attribute, *value)
	}
	seen[*value] = true
}

func checkWordComments(doc, comments *element, out *checkReport) {
	ids := map[string]bool{}
	if comments != nil {
		for _, node := range wordElements(comments, "comment") {
			ids[stringOr(node.wordAttr("id"), "null")] = true
		}
	}
	for _, tag := range []string{"commentReference", "commentRangeStart", "commentRangeEnd"} {
		for _, node := range wordElements(doc, tag) {
			id := stringOr(node.wordAttr("id"), "null")
			if !ids[id] {
				out.add("dangling-comment", wordMain, "w:%s w:id=\"%s\" has no w:comment", tag, id)
			}
		}
	}
}

func oversizedParagraphID(text string) bool {
	text = strings.TrimPrefix(strings.TrimSpace(text), "+")
	if strings.HasPrefix(strings.ToLower(text), "0x") {
		text = text[2:]
	}
	if end := strings.IndexFunc(text, func(c rune) bool {
		return !strings.ContainsRune("0123456789abcdefABCDEF", c)
	}); end >= 0 {
		text = text[:end]
	}
	number, _ := strconv.ParseUint(text, 16, 64)
	return number >= 0x80000000
}

func clipUTF16(text string, units int) string {
	for index, c := range text {
		units -= utf16.RuneLen(c)
		if units < 0 {
			return text[:index]
		}
	}
	return text
}
