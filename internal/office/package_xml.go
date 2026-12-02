package office

import (
	"bytes"
	"encoding/xml"
	"io"
	"strings"
)

type xmlWhitespaceEdit struct {
	start  int
	end    int
	insert string
}

type xmlMemberNode struct {
	closeAt   int
	preserved bool
	mixed     bool
	children  []xmlMemberChild
}

type xmlMemberChild struct {
	at   int
	node *xmlMemberNode
}

// formatPackageXML retains the original namespace prefixes and mixed content.
// It inserts or removes indentation around structural children only.
func formatPackageXML(source []byte, pretty bool) []byte {
	decoder := xml.NewDecoder(bytes.NewReader(source))
	var root *xmlMemberNode
	var stack []*xmlMemberNode
	var edits []xmlWhitespaceEdit
	elements, tokens := 0, 0
	for {
		from := int(decoder.InputOffset())
		token, err := decoder.Token()
		if err == io.EOF {
			break
		}
		tokens++
		if err != nil || tokens > 3*maxXMLElements {
			return source
		}
		to := int(decoder.InputOffset())
		var parent *xmlMemberNode
		if len(stack) > 0 {
			parent = stack[len(stack)-1]
		}
		switch node := token.(type) {
		case xml.Directive:
			return source
		case xml.StartElement:
			elements++
			if len(stack) >= maxXMLDepth || elements > maxXMLElements ||
				(parent == nil && root != nil) {
				return source
			}
			entry := &xmlMemberNode{}
			for _, attr := range node.Attr {
				if attr.Name.Space == xmlNamespace && attr.Name.Local == "space" && attr.Value == "preserve" {
					entry.preserved = true
				}
			}
			if parent != nil {
				entry.preserved = entry.preserved || parent.preserved
				if pretty {
					parent.children = append(parent.children, xmlMemberChild{at: from, node: entry})
				}
			} else {
				root = entry
			}
			// Text-bearing tags retain boundary whitespace even without
			// xml:space. This applies to these tags and to their text nodes.
			entry.preserved = entry.preserved || protectsOfficeText(node.Name)
			stack = append(stack, entry)
		case xml.EndElement:
			parent.closeAt = from
			stack = stack[:len(stack)-1]
		case xml.CharData:
			if parent != nil {
				parent.mixed = true
			}
			if !pretty && (parent == nil || !parent.preserved) &&
				!bytes.HasPrefix(source[from:to], []byte("<![CDATA[")) && len(bytes.TrimSpace(node)) == 0 {
				edits = append(edits, xmlWhitespaceEdit{start: from, end: to})
			}
		case xml.ProcInst, xml.Comment:
			if pretty && parent != nil {
				parent.children = append(parent.children, xmlMemberChild{at: from})
			}
		}
	}
	if root == nil || len(stack) > 0 {
		return source
	}
	if pretty {
		root.indent(0, &edits)
	}
	if len(edits) == 0 {
		return source
	}
	var size = len(source)
	for _, edit := range edits {
		size += len(edit.insert) - (edit.end - edit.start)
		if size > maxXMLBytes {
			return source
		}
	}
	var out bytes.Buffer
	out.Grow(size)
	offset := 0
	for _, edit := range edits {
		out.Write(source[offset:edit.start])
		out.WriteString(edit.insert)
		offset = edit.end
	}
	out.Write(source[offset:])
	return out.Bytes()
}

func (node *xmlMemberNode) indent(depth int, edits *[]xmlWhitespaceEdit) {
	if node.preserved || node.mixed || len(node.children) == 0 {
		return
	}
	padding := "\n" + strings.Repeat("  ", depth+1)
	for _, child := range node.children {
		*edits = append(*edits, xmlWhitespaceEdit{start: child.at, end: child.at, insert: padding})
		if child.node != nil {
			child.node.indent(depth+1, edits)
		}
	}
	*edits = append(*edits, xmlWhitespaceEdit{start: node.closeAt, end: node.closeAt, insert: "\n" + strings.Repeat("  ", depth)})
}

func protectsOfficeText(name xml.Name) bool {
	if name.Space == wordNamespace || name.Space == strictWord {
		return name.Local == "t" || name.Local == "delText" || name.Local == "instrText"
	}
	return name.Local == "t" && (name.Space == drawingNS || name.Space == strictDrawingNS ||
		name.Space == "http://schemas.openxmlformats.org/officeDocument/2006/math" ||
		name.Space == "http://purl.oclc.org/ooxml/officeDocument/math")
}
