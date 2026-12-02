package office

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"strconv"
	"strings"
)

const (
	wordRelsPart  = "word/_rels/document.xml.rels"
	wordTypesPart = "[Content_Types].xml"
)

func (edit *wordEdit) addComment(settings json.RawMessage) error {
	var args struct {
		Paragraph, Text, Anchor string
		Author, Initials        *string
	}
	if err := json.Unmarshal(settings, &args); err != nil {
		return err
	}
	p, err := edit.block(args.Paragraph)
	if err != nil {
		return err
	}
	if !p.is("p") {
		return fmt.Errorf("no paragraph %s", args.Paragraph)
	}
	var first, last *wordEditNode
	if args.Anchor != "" {
		first, last = wordCommentRuns(p, args.Anchor)
		if first == nil {
			return fmt.Errorf("anchor \"%s\" not found in %s", args.Anchor, args.Paragraph)
		}
	}
	ns := p.name.Space
	if edit.pkg.parts[wordComments] == nil {
		if err := edit.createCommentPart(ns); err != nil {
			return err
		}
	}
	comments, err := edit.document(wordComments)
	if err != nil {
		return err
	}
	if !comments.root.is("comments") {
		return fmt.Errorf("%s has no comments root", wordComments)
	}
	var greatest int64
	for _, row := range comments.root.descendants("comment") {
		if id, err := strconv.ParseInt(row.wordAttribute("id"), 10, 64); err == nil {
			greatest = max(greatest, id)
		}
	}
	if greatest >= (1<<53)-1 {
		return fmt.Errorf("comment identifier limit reached")
	}
	id := wordAttribute("id", strconv.FormatInt(greatest+1, 10))
	author, initials := "Bot", "B"
	if args.Author != nil {
		author = *args.Author
	}
	if args.Initials != nil {
		initials = *args.Initials
	}
	commentNS := comments.root.name.Space
	comment := newWordEditNode(commentNS, "comment", id, wordAttribute("author", author), wordAttribute("initials", initials))
	comment.add(wordParagraph(commentNS, nil, nil, args.Text))
	comments.root.add(comment)
	edit.metadata[wordComments] = true
	begin := newWordEditNode(ns, "commentRangeStart", id)
	end := newWordEditNode(ns, "commentRangeEnd", id)
	reference := newWordEditNode(ns, "r")
	reference.add(newWordEditNode(ns, "commentReference", id))
	if first != nil {
		first.parent.insert(first.position(), begin)
		last.parent.insert(last.position()+1, end, reference)
	} else {
		at := 0
		if properties := p.child("pPr"); properties != nil {
			at = properties.position() + 1
		}
		p.insert(at, begin)
		p.add(end, reference)
	}
	edit.mark(wordMain)
	return nil
}

func wordAttribute(name, value string) xml.Attr {
	return xml.Attr{Name: xml.Name{Space: "w", Local: name}, Value: value}
}

func (edit *wordEdit) createCommentPart(ns string) error {
	const packageRelsNS = "http://schemas.openxmlformats.org/package/2006/relationships"
	const packageTypesNS = "http://schemas.openxmlformats.org/package/2006/content-types"
	create := func(name string, data []byte) {
		edit.pkg.partNames = append(edit.pkg.partNames, name)
		edit.pkg.parts[name] = memoryOfficePart(data)
	}
	create(wordComments, []byte(`<w:comments xmlns:w="`+ns+`"/>`))
	if edit.pkg.parts[wordRelsPart] == nil {
		create(wordRelsPart, []byte(`<Relationships xmlns="`+packageRelsNS+`"/>`))
	}
	rels, err := edit.document(wordRelsPart)
	if err != nil {
		return err
	}
	taken := map[string]bool{}
	for _, node := range rels.root.children {
		if node.name.Local == "Relationship" {
			taken[node.attribute("", "Id")] = true
		}
	}
	id := ""
	for i := 1; ; i++ {
		id = "rId" + strconv.Itoa(i)
		if !taken[id] {
			break
		}
	}
	relNS := relationshipNamespace
	if ns == strictWord {
		relNS = strictRelationshipNamespace
	}
	var relation bytes.Buffer
	appendRelationship(&relation, true, relationship{id: id, kind: relNS + "/comments", target: "comments.xml"})
	fragment, err := parseWordEditXML(relation.Bytes())
	if err != nil {
		return err
	}
	rels.root.add(fragment.root)
	edit.metadata[wordRelsPart] = true

	types, err := edit.document(wordTypesPart)
	if err != nil {
		return err
	}
	for _, node := range types.root.children {
		if node.name.Local == "Override" && node.attribute("", "PartName") == "/"+wordComments {
			return nil
		}
	}
	override := `<Override xmlns="` + packageTypesNS + `" PartName="/` + wordComments +
		`" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.comments+xml"/>`
	fragment, err = parseWordEditXML([]byte(override))
	if err != nil {
		return err
	}
	types.root.add(fragment.root)
	edit.metadata[wordTypesPart] = true
	return nil
}

func wordCommentRuns(paragraph *wordEditNode, anchor string) (first, last *wordEditNode) {
	var joined strings.Builder
	var spans []wordTextSpan
	for _, run := range paragraph.descendants("r") {
		parent := run.parent
		for parent != nil && !parent.is("p") && !parent.is("del") && !parent.is("moveFrom") {
			parent = parent.parent
		}
		if parent != paragraph {
			continue
		}
		start := joined.Len()
		for _, text := range run.descendants("t") {
			joined.WriteString(text.text())
		}
		spans = append(spans, wordTextSpan{run, start, joined.Len()})
	}
	text := joined.String()
	start := strings.Index(text, anchor)
	if start < 0 {
		return nil, nil
	}
	end := start + len(anchor)
	locate := func(offset int) int {
		for i, span := range spans {
			if offset < span.end {
				return i
			}
		}
		return len(spans) - 1
	}
	left, right := locate(start), locate(end)
	l, r := spans[left], spans[right]
	last = r.node
	switch {
	case end == r.end:
	case end == r.start:
		last = spans[right-1].node
	default:
		splitWordCommentRun(last, text[r.start:end], text[end:r.end])
	}
	first = l.node
	if start != l.start {
		rightEdge := l.end
		if left == right {
			rightEdge = end
		}
		first = splitWordCommentRun(first, text[l.start:start], text[start:rightEdge])
		if left == right {
			last = first
		}
	}
	return first, last
}

func splitWordCommentRun(run *wordEditNode, first, next string) *wordEditNode {
	clone := *run
	clone.children = nil
	if style := run.child("rPr"); style != nil {
		clone.add(style.clone())
	}
	text := newWordEditNode(run.name.Space, "t")
	text.replaceText(next, true)
	clone.add(text)
	for i, node := range run.descendants("t") {
		value := ""
		if i == 0 {
			value = first
		}
		node.replaceText(value, strings.TrimSpace(value) != value)
	}
	run.parent.insert(run.position()+1, &clone)
	return &clone
}
