package office

import (
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"slices"
)

type xmlOffsets struct {
	name     xml.Name
	attrs    []xml.Attr
	start    int
	openEnd  int
	closeAt  int
	end      int
	children []*xmlOffsets
}

func indexOfficeXML(source []byte) (*xmlOffsets, error) {
	decoder := xml.NewDecoder(bytes.NewReader(source))
	var root *xmlOffsets
	var stack []*xmlOffsets
	count := 0
	for {
		from := int(decoder.InputOffset())
		token, err := decoder.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		to := int(decoder.InputOffset())
		switch node := token.(type) {
		case xml.Directive:
			return nil, errors.New("XML directives are unsupported")
		case xml.StartElement:
			count++
			if len(stack) >= maxXMLDepth || count > maxXMLElements {
				return nil, errors.New("XML structure exceeds package limits")
			}
			next := &xmlOffsets{name: node.Name, attrs: node.Attr, start: from, openEnd: to}
			if len(stack) != 0 {
				parent := stack[len(stack)-1]
				parent.children = append(parent.children, next)
			} else if root != nil {
				return nil, errors.New("multiple XML roots")
			} else {
				root = next
			}
			stack = append(stack, next)
		case xml.EndElement:
			top := stack[len(stack)-1]
			top.closeAt, top.end = from, to
			stack = stack[:len(stack)-1]
		}
	}
	if root == nil || len(stack) != 0 {
		return nil, errors.New("missing complete XML root")
	}
	return root, nil
}

func (node *xmlOffsets) tag() string {
	return officePrefixes[node.name.Space] + ":" + node.name.Local
}

func (node *xmlOffsets) each(visit func(*xmlOffsets)) {
	if node == nil {
		return
	}
	visit(node)
	for _, child := range node.children {
		child.each(visit)
	}
}

func (node *xmlOffsets) first(tag string) *xmlOffsets {
	if node != nil {
		for _, child := range node.children {
			if child.tag() == tag {
				return child
			}
			if found := child.first(tag); found != nil {
				return found
			}
		}
	}
	return nil
}

func (node *xmlOffsets) attribute(name string) string {
	if node != nil {
		for _, attr := range node.attrs {
			if attr.Name.Space == "" && attr.Name.Local == name {
				return attr.Value
			}
		}
	}
	return ""
}

func (node *xmlOffsets) sourceTag(source []byte) []byte {
	raw := source[node.start+1 : node.openEnd]
	pos := bytes.IndexAny(raw, " \t\r\n/>")
	if pos >= 0 {
		return raw[:pos]
	}
	return nil
}

func applyOfficeXMLEdits(source []byte, edits []xmlWhitespaceEdit) ([]byte, error) {
	slices.SortStableFunc(edits, func(a, b xmlWhitespaceEdit) int { return a.start - b.start })
	offset := 0
	var out bytes.Buffer
	for _, edit := range edits {
		if edit.start < offset || edit.end < edit.start || edit.end > len(source) {
			return nil, errors.New("overlapping XML edits in Office package")
		}
		out.Write(source[offset:edit.start])
		out.WriteString(edit.insert)
		offset = edit.end
		if out.Len() > maxXMLBytes {
			return nil, errors.New("an XML edit exceeds the Office package limit")
		}
	}
	out.Write(source[offset:])
	if out.Len() > maxXMLBytes {
		return nil, errors.New("an XML edit exceeds the Office package limit")
	}
	return out.Bytes(), nil
}
