package office

import (
	"bytes"
	"encoding/xml"
	"slices"
	"strings"
)

func (edit *wordEdit) resolveChanges(accept bool) error {
	for _, name := range edit.pkg.partNames {
		if !wordEditablePart(name) && name != "word/comments.xml" {
			continue
		}
		doc, err := edit.document(name)
		if err != nil {
			return err
		}
		if resolveWordRevisions(doc.root, accept) {
			edit.mark(name)
		}
	}
	return nil
}

func resolveWordRevisions(root *wordEditNode, accept bool) bool {
	dirty := false
	// A paragraph mark is resolved before wrappers because it can merge the
	// entire paragraph into the following one and retain that paragraph's style.
	for _, p := range root.descendants("p") {
		pPr := p.child("pPr")
		mark := pPr.child("rPr")
		if deleted := mark.child("del"); deleted != nil {
			dirty = true
			if !accept || !mergeWordParagraph(p, pPr) {
				deleted.remove()
			}
		} else if inserted := mark.child("ins"); inserted != nil {
			dirty = true
			if accept || !mergeWordParagraph(p, pPr) {
				inserted.remove()
			}
		}
	}
	for _, row := range root.descendants("tr") {
		properties := row.child("trPr")
		if inserted := properties.child("ins"); inserted != nil {
			dirty = true
			if accept {
				inserted.remove()
			} else {
				row.remove()
			}
		} else if deleted := properties.child("del"); deleted != nil {
			dirty = true
			if accept {
				row.remove()
			} else {
				deleted.remove()
			}
		}
	}
	for _, node := range wordEditNodes(root) {
		if node.parent != nil && node.is(node.name.Local) && wordRevisionRange(node.name.Local) {
			node.remove()
			dirty = true
		}
	}
	for _, node := range wordEditNodes(root) {
		if node.parent != nil && node.is(node.name.Local) && resolveWordRevision(node, accept) {
			dirty = true
		}
	}
	return dirty
}

func wordRevisionRange(tag string) bool {
	switch tag {
	case "moveFromRangeStart", "moveFromRangeEnd", "moveToRangeStart", "moveToRangeEnd",
		"customXmlInsRangeStart", "customXmlInsRangeEnd", "customXmlDelRangeStart", "customXmlDelRangeEnd",
		"customXmlMoveFromRangeStart", "customXmlMoveFromRangeEnd", "customXmlMoveToRangeStart", "customXmlMoveToRangeEnd":
		return true
	default:
		return false
	}
}

func resolveWordRevision(node *wordEditNode, accept bool) bool {
	switch node.name.Local {
	case "ins", "moveTo":
		if accept {
			liftWordRevision(node)
		} else {
			node.remove()
		}
	case "del", "moveFrom":
		if accept {
			node.remove()
		} else {
			for _, text := range node.descendants("delText") {
				text.rename("t")
			}
			liftWordRevision(node)
		}
	case "numberingChange":
		node.remove()
	case "pPrChange", "rPrChange", "tblPrChange", "tcPrChange", "trPrChange", "sectPrChange":
		if !accept {
			restoreWordPropertyRevision(node)
		}
		node.remove()
	case "cellIns", "cellDel":
		cell := node.parent
		for cell != nil && !cell.is("tc") {
			cell = cell.parent
		}
		if cell == nil {
			return false
		}
		if cell.parent != nil && (accept && node.is("cellDel") || !accept && node.is("cellIns")) {
			cell.remove()
		}
		node.remove()
	default:
		return false
	}
	return true
}

func wordEditNodes(root *wordEditNode) []*wordEditNode {
	var nodes []*wordEditNode
	root.visit(func(node *wordEditNode) { nodes = append(nodes, node) })
	return nodes
}

func mergeWordParagraph(p, pPr *wordEditNode) bool {
	if p.parent == nil {
		return false
	}
	siblings := p.parent.children
	position := p.position() + 1
	if position >= len(siblings) || !siblings[position].is("p") {
		return false
	}
	next := siblings[position]
	at := 0
	if properties := next.child("pPr"); properties != nil {
		at = properties.position() + 1
	}
	children := slices.DeleteFunc(slices.Clone(p.children), func(node *wordEditNode) bool { return node == pPr })
	for _, child := range children {
		child.copyWordNamespaces(p)
	}
	next.insert(at, children...)
	p.remove()
	return true
}

func liftWordRevision(node *wordEditNode) {
	for _, child := range node.children {
		child.copyWordNamespaces(node)
	}
	parent, at := node.parent, node.position()
	parent.insert(at, node.children...)
	node.remove()
}

func restoreWordPropertyRevision(change *wordEditNode) {
	parent := change.parent
	var stored *wordEditNode
	for _, c := range change.children {
		if c.name.Local != "" {
			stored = c
			break
		}
	}
	keep := func(child *wordEditNode) bool {
		if parent.is("pPr") {
			return child.is("rPr") || child.is("sectPr")
		}
		if parent.is("sectPr") {
			return child.is("headerReference") || child.is("footerReference")
		}
		return false
	}
	var retained []*wordEditNode
	for _, node := range slices.Clone(parent.children) {
		switch {
		case node == change:
		case keep(node):
			retained = append(retained, node)
		default:
			node.remove()
		}
	}
	if stored == nil {
		return
	}
	at := change.position()
	if len(retained) > 0 {
		if parent.is("sectPr") {
			at = retained[len(retained)-1].position() + 1
		} else {
			at = retained[0].position()
		}
	}
	for _, child := range stored.children {
		child.copyWordNamespaces(stored, change)
	}
	parent.insert(at, stored.children...)
}

func (node *wordEditNode) rename(local string) {
	end := strings.IndexAny(node.head, " \t\r\n/>")
	qualified := node.head[1:end]
	name := strings.TrimSuffix(qualified, node.name.Local) + local
	node.head = "<" + name + node.head[end:]
	if node.tail != "" {
		node.tail = "</" + name + node.tail[2+len(qualified):]
	}
	node.name.Local = local
}

// When a change wrapper disappears, keep declarations its retained children
// inherited. Older prefixes outside the wrapper still apply through the parent.
func (node *wordEditNode) copyWordNamespaces(scopes ...*wordEditNode) {
	if node.name.Local == "" {
		return
	}
	token, _ := xml.NewDecoder(strings.NewReader(node.head)).Token()
	start, ok := token.(xml.StartElement)
	if !ok {
		return
	}
	declared := map[xml.Name]bool{}
	for _, attr := range start.Attr {
		declared[attr.Name] = true
	}
	var attributes bytes.Buffer
	for _, scope := range scopes {
		for _, attr := range scope.attrs {
			if declared[attr.Name] || attr.Name.Local != "xmlns" && attr.Name.Space != "xmlns" {
				continue
			}
			qname := attr.Name.Local
			if attr.Name.Space != "" {
				qname = attr.Name.Space + ":" + qname
			}
			appendXMLAttribute(&attributes, qname, attr.Value)
			declared[attr.Name] = true
			node.attrs = append(slices.Clone(node.attrs), attr)
		}
	}
	end := len(node.head) - 1
	if strings.HasSuffix(node.head, "/>") {
		end--
	}
	node.head = node.head[:end] + attributes.String() + node.head[end:]
}
