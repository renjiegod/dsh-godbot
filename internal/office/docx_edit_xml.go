package office

import (
	"bytes"
	"encoding/xml"
	"io"
	"slices"
	"strings"
)

// wordEditNode keeps the original XML spelling and whitespace around changed
// nodes. Block pointers remain stable while successive operations edit the tree.
type wordEditNode struct {
	name     xml.Name
	attrs    []xml.Attr
	head     string
	tail     string
	children []*wordEditNode
	parent   *wordEditNode
}

type wordEditXML struct {
	root          *wordEditNode
	before, after string
}

func parseWordEditXML(data []byte) (wordEditXML, error) {
	index, err := indexOfficeXML(data)
	if err != nil {
		return wordEditXML{}, err
	}
	raw := string(data)
	var convert func(*xmlOffsets, *wordEditNode) *wordEditNode
	convert = func(offset *xmlOffsets, parent *wordEditNode) *wordEditNode {
		node := &wordEditNode{
			name: offset.name, attrs: offset.attrs, head: raw[offset.start:offset.openEnd],
			tail: raw[offset.closeAt:offset.end], parent: parent,
		}
		pos := offset.openEnd
		for _, child := range offset.children {
			if pos < child.start {
				node.add(&wordEditNode{head: raw[pos:child.start]})
			}
			node.children = append(node.children, convert(child, node))
			pos = child.end
		}
		if pos < offset.closeAt {
			node.add(&wordEditNode{head: raw[pos:offset.closeAt]})
		}
		return node
	}
	return wordEditXML{root: convert(index, nil), before: raw[:index.start], after: raw[index.end:]}, nil
}

func (document wordEditXML) render() ([]byte, error) {
	var out bytes.Buffer
	out.WriteString(document.before)
	if err := document.root.render(&out); err != nil {
		return nil, err
	}
	out.WriteString(document.after)
	if out.Len() > maxXMLBytes {
		return nil, bad("package", "an XML edit exceeds the Office package limit")
	}
	return out.Bytes(), nil
}

func (node *wordEditNode) render(out *bytes.Buffer) error {
	out.WriteString(node.head)
	if out.Len() > maxXMLBytes {
		return bad("package", "an XML edit exceeds the Office package limit")
	}
	for _, child := range node.children {
		if err := child.render(out); err != nil {
			return err
		}
	}
	out.WriteString(node.tail)
	return nil
}

func (node *wordEditNode) is(name string) bool {
	return node != nil && node.name.Local == name &&
		(node.name.Space == wordNamespace || node.name.Space == strictWord)
}

func (node *wordEditNode) attribute(space, name string) string {
	if node != nil {
		for _, attr := range node.attrs {
			if attr.Name.Local == name && attr.Name.Space == space {
				return attr.Value
			}
		}
	}
	return ""
}

func (node *wordEditNode) wordAttribute(name string) string {
	if value := node.attribute(wordNamespace, name); value != "" {
		return value
	}
	return node.attribute(strictWord, name)
}

func (node *wordEditNode) elements(name string) []*wordEditNode {
	var out []*wordEditNode
	if node != nil {
		for _, child := range node.children {
			if child.is(name) {
				out = append(out, child)
			}
		}
	}
	return out
}

func (node *wordEditNode) child(name string) *wordEditNode {
	if node != nil {
		for _, child := range node.children {
			if child.is(name) {
				return child
			}
		}
	}
	return nil
}

func (node *wordEditNode) visit(f func(*wordEditNode)) {
	f(node)
	for _, child := range node.children {
		if child.name.Local != "" {
			child.visit(f)
		}
	}
}

func (node *wordEditNode) descendants(name string) []*wordEditNode {
	var out []*wordEditNode
	if node != nil {
		for _, child := range node.children {
			if child.name.Local == "" {
				continue
			}
			child.visit(func(candidate *wordEditNode) {
				if candidate.is(name) {
					out = append(out, candidate)
				}
			})
		}
	}
	return out
}

func (node *wordEditNode) position() int {
	return slices.Index(node.parent.children, node)
}

func (node *wordEditNode) add(children ...*wordEditNode) {
	if len(children) != 0 {
		node.insert(len(node.children), children...)
	}
}

func (node *wordEditNode) insert(at int, children ...*wordEditNode) {
	if strings.HasSuffix(node.head, "/>") {
		qualified := node.head[1:strings.IndexAny(node.head, " \r\n\t/>")]
		node.head = strings.TrimSuffix(node.head, "/>") + ">"
		node.tail = "</" + qualified + ">"
	}
	for _, child := range children {
		child.parent = node
	}
	node.children = slices.Insert(node.children, at, children...)
}

func (node *wordEditNode) remove() {
	at := node.position()
	node.parent.children = slices.Delete(node.parent.children, at, at+1)
	node.parent = nil
}

func (node *wordEditNode) clone() *wordEditNode {
	copy := *node
	copy.children = nil
	copy.parent = nil
	for _, child := range node.children {
		copy.add(child.clone())
	}
	return &copy
}

func newWordEditNode(ns, name string, attrs ...xml.Attr) *wordEditNode {
	var open bytes.Buffer
	open.WriteString("<w:" + name)
	appendXMLAttribute(&open, "xmlns:w", ns)
	for _, attr := range attrs {
		appendXMLAttribute(&open, attr.Name.Space+":"+attr.Name.Local, attr.Value)
	}
	open.WriteByte('>')
	parsed := make([]xml.Attr, 0, len(attrs)+1)
	parsed = append(parsed, xml.Attr{Name: xml.Name{Space: "xmlns", Local: "w"}, Value: ns})
	for _, attr := range attrs {
		attr.Name.Space = ns
		parsed = append(parsed, attr)
	}
	return &wordEditNode{name: xml.Name{Space: ns, Local: name}, attrs: parsed, head: open.String(), tail: "</w:" + name + ">"}
}

const wordXMLNamespace = "http://www.w3.org/XML/1998/namespace"

func (node *wordEditNode) replaceText(value string, preserve bool) {
	var escaped bytes.Buffer
	xml.EscapeText(&escaped, []byte(value))
	clear(node.children)
	node.children = nil
	node.add(&wordEditNode{head: escaped.String()})
	if preserve && node.attribute(wordXMLNamespace, "space") != "preserve" {
		raw := []byte(node.head)
		token, err := xml.NewDecoder(bytes.NewReader(raw)).Token()
		if start, ok := token.(xml.StartElement); err == nil && ok {
			part := repairPart{data: raw}
			part.setAttr(&xmlOffsets{openEnd: len(raw), attrs: start.Attr}, wordXMLNamespace, "space", "xml:space", "preserve")
			if updated, err := applyOfficeXMLEdits(raw, part.edits); err == nil {
				node.head = string(updated)
			}
		}
	}
}

func (node *wordEditNode) text() string {
	var raw bytes.Buffer
	for _, child := range node.children {
		if child.render(&raw) != nil {
			return ""
		}
	}
	decoder := xml.NewDecoder(&raw)
	var text strings.Builder
	for {
		token, err := decoder.Token()
		if err != nil {
			if err == io.EOF {
				return text.String()
			}
			return ""
		}
		if chars, ok := token.(xml.CharData); ok {
			text.Write(chars)
		}
	}
}

func wordParagraph(ns string, pPr, rPr *wordEditNode, value string) *wordEditNode {
	paragraph := newWordEditNode(ns, "p")
	if pPr != nil {
		paragraph.add(pPr)
	}
	paragraph.add(wordRun(ns, rPr, value))
	return paragraph
}

func wordRun(ns string, rPr *wordEditNode, value string) *wordEditNode {
	run := newWordEditNode(ns, "r")
	if rPr != nil {
		run.add(rPr)
	}
	text := newWordEditNode(ns, "t")
	text.replaceText(value, true)
	run.add(text)
	return run
}
