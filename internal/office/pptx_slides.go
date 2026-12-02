package office

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

const presentationRels = "ppt/_rels/presentation.xml.rels"
const contentTypeManifest = "[Content_Types].xml"

type slideEditReport struct {
	File       string   `json:"file"`
	Order      []int    `json:"order"`
	Duplicated []int    `json:"duplicated"`
	Removed    []string `json:"removed"`
}

type slideEntry struct {
	node *xmlOffsets
	rel  relationship
	part string
}

func editPresentationSlides(pkg *documentPackage, opts options, source string) (slideEditReport, error) {
	out := slideEditReport{File: opts.output, Duplicated: []int{}, Removed: []string{}}
	if opts.inPlace {
		out.File = source
	}
	if opts.order == "" {
		return slideEditReport{}, bad("usage", "pptx slides needs --order 3,1,1,5")
	}
	if out.File == "" {
		return slideEditReport{}, bad("usage", "an edit writes to -o <file> or --in-place")
	}
	main, root, err := indexedSlidePart(pkg, presentationMain)
	if err != nil {
		return slideEditReport{}, err
	}
	list := root.first("p:sldIdLst")
	if list == nil || list.closeAt < list.openEnd {
		return slideEditReport{}, bad("package", "missing slide order in %s", presentationMain)
	}
	entries, err := slideEntries(pkg, list)
	if err != nil {
		return slideEditReport{}, err
	}
	if strings.Count(opts.order, ",") >= maxPackageParts {
		return slideEditReport{}, bad("package", "too many entries in slide order")
	}
	for value := range strings.SplitSeq(opts.order, ",") {
		pos, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil || pos < 1 || pos > len(entries) {
			return slideEditReport{}, bad("error", "no slide at position %s", strings.TrimSpace(value))
		}
		out.Order = append(out.Order, pos)
	}
	rels, err := pkg.relationshipList(presentationMain)
	if err != nil {
		return slideEditReport{}, err
	}
	manifest, manifestRoot, err := indexedSlidePart(pkg, contentTypeManifest)
	if err != nil {
		return slideEditReport{}, err
	}
	clones := newSlideCopies(pkg, manifestRoot)
	seen, kept, taken := map[int]bool{}, map[string]bool{}, map[string]bool{}
	for _, rel := range rels {
		taken[rel.id] = true
	}
	slideID := uint64(256)
	for _, entry := range entries {
		id, err := strconv.ParseUint(entry.node.attribute("id"), 10, 32)
		if err != nil || id >= 1<<31 {
			return slideEditReport{}, bad("package", "invalid slide identifier in %s", presentationMain)
		}
		slideID = max(slideID, id)
	}
	nextRel, nextPart := 1, 1
	var ordered, addedRels bytes.Buffer
	for _, pos := range out.Order {
		entry := entries[pos-1]
		if !seen[pos] {
			if pkg.parts[entry.part] == nil {
				return slideEditReport{}, bad("package", "%s missing", entry.part)
			}
			seen[pos], kept[entry.rel.id] = true, true
			ordered.Write(main[entry.node.start:entry.node.end])
			continue
		}
		for taken["rId"+strconv.Itoa(nextRel)] {
			nextRel++
		}
		relID := "rId" + strconv.Itoa(nextRel)
		nextRel++
		var dest string
		for {
			dest = fmt.Sprintf("ppt/slides/slide%d.xml", nextPart)
			nextPart++
			if clones.pkg.parts[dest] == nil && clones.pkg.parts[slideRelName(dest)] == nil {
				break
			}
		}
		if err := clones.duplicate(entry.part, dest); err != nil {
			return slideEditReport{}, err
		}
		slideID++
		if slideID >= 1<<31 {
			return slideEditReport{}, bad("package", "no slide identifiers remain above the highest existing identifier")
		}
		relNS := relationshipNamespace
		if entry.node.name.Space == strictPresentationNS {
			relNS = strictRelationshipNamespace
		}
		fmt.Fprintf(&ordered, `<p:sldId xmlns:p="%s" xmlns:r="%s" id="%d" r:id="%s"/>`,
			entry.node.name.Space, relNS, slideID, relID)
		appendRelationship(&addedRels, true, relationship{
			id: relID, kind: entry.rel.kind, target: strings.TrimPrefix(dest, "ppt/"),
		})
		out.Duplicated = append(out.Duplicated, pos)
	}
	updated, err := rewriteSlideDeck(clones, main, list, ordered.String(), manifest, manifestRoot, kept, addedRels.String())
	if err != nil {
		return slideEditReport{}, err
	}
	cleanup, edges, err := planOfficeClean(updated, false)
	if err != nil {
		return slideEditReport{}, err
	}
	removed := make(map[string]bool, len(cleanup.Removed))
	for _, name := range cleanup.Removed {
		removed[name] = true
	}
	for _, entry := range entries {
		if removed[entry.part] {
			out.Removed = append(out.Removed, entry.part)
			delete(removed, entry.part)
		}
	}
	for _, name := range cleanup.Removed {
		if removed[name] {
			out.Removed = append(out.Removed, name)
		}
	}
	updated, err = applyOfficeClean(updated, cleanup.Removed, edges)
	if err != nil {
		return slideEditReport{}, err
	}
	if err := writeOfficeReplacement(out.File, updated); err != nil {
		return slideEditReport{}, err
	}
	return out, nil
}

func indexedSlidePart(pkg *documentPackage, name string) ([]byte, *xmlOffsets, error) {
	part := pkg.parts[name]
	if part == nil {
		return nil, nil, bad("package", "%s missing", name)
	}
	raw, err := readOfficeXMLPart(part)
	if err != nil {
		return nil, nil, err
	}
	root, err := indexOfficeXML(raw)
	if err != nil {
		return nil, nil, bad("xml", "%s: %v", name, err)
	}
	return raw, root, nil
}

func slideEntries(pkg *documentPackage, list *xmlOffsets) ([]slideEntry, error) {
	rels, err := pkg.relationships(presentationMain)
	if err != nil {
		return nil, err
	}
	var entries []slideEntry
	for _, node := range list.children {
		if node.tag() != "p:sldId" {
			continue
		}
		var rel relationship
		for _, attr := range node.attrs {
			if attr.Name.Local == "id" && (attr.Name.Space == relationshipNamespace || attr.Name.Space == strictRelationshipNamespace) {
				rel = rels[attr.Value]
			}
		}
		part, err := followPart(presentationMain, rel)
		if err != nil {
			return nil, err
		}
		if part != "" {
			entries = append(entries, slideEntry{node, rel, part})
		}
	}
	return entries, nil
}

func rewriteSlideDeck(copies *slideCopies, main []byte, list *xmlOffsets, order string, manifest []byte, types *xmlOffsets, keep map[string]bool, addedRels string) (*documentPackage, error) {
	pkg := copies.pkg
	presentation, err := applyOfficeXMLEdits(main, []xmlWhitespaceEdit{{start: list.openEnd, end: list.closeAt, insert: order}})
	if err != nil {
		return nil, err
	}
	rels, root, err := indexedSlidePart(pkg, presentationRels)
	if err != nil {
		return nil, err
	}
	var relEdits []xmlWhitespaceEdit
	for _, child := range root.children {
		if child.name.Local == "Relationship" && path.Base(child.attribute("Type")) == "slide" && !keep[child.attribute("Id")] {
			relEdits = append(relEdits, xmlWhitespaceEdit{start: child.start, end: child.end})
		}
	}
	if addedRels != "" {
		if root.closeAt < root.openEnd {
			return nil, bad("package", "missing slide relationships")
		}
		relEdits = append(relEdits, xmlWhitespaceEdit{start: root.closeAt, end: root.closeAt, insert: addedRels})
	}
	rels, err = applyOfficeXMLEdits(rels, relEdits)
	if err != nil {
		return nil, err
	}
	edits := map[string][]byte{presentationMain: presentation, presentationRels: rels}
	if copies.addedTypes.Len() > 0 {
		if types.closeAt < types.openEnd {
			return nil, bad("package", "missing slide content type overrides")
		}
		manifest, err = applyOfficeXMLEdits(manifest, []xmlWhitespaceEdit{{start: types.closeAt, end: types.closeAt, insert: copies.addedTypes.String()}})
		if err != nil {
			return nil, err
		}
		edits[contentTypeManifest] = manifest
	}
	return withOfficeEdits(pkg, edits), nil
}

type slideCopies struct {
	pkg        *documentPackage
	types      map[string]string
	size       uint64
	addedTypes bytes.Buffer
}

func newSlideCopies(pkg *documentPackage, types *xmlOffsets) *slideCopies {
	out := &slideCopies{pkg: withOfficeEdits(pkg, nil), types: map[string]string{}}
	for _, node := range types.children {
		if node.name.Local == "Override" {
			out.types[strings.TrimPrefix(node.attribute("PartName"), "/")] = node.attribute("ContentType")
		}
	}
	for _, part := range pkg.parts {
		out.size += part.size
	}
	return out
}

func (c *slideCopies) add(name string, part *documentPart) error {
	if !validPartName(name) || c.pkg.parts[name] != nil {
		return bad("package", "invalid destination for a copied part: %s", name)
	}
	if len(c.pkg.partNames) >= maxPackageParts || part.size > maxPackageBytes-c.size {
		return bad("package", "duplicated slides exceed the Office package limits")
	}
	c.pkg.partNames = append(c.pkg.partNames, name)
	c.pkg.parts[name] = part
	c.size += part.size
	return nil
}

var numberedOfficePart = regexp.MustCompile(`^(.*?)([0-9]+)?(\.[^.]+)$`)
var immediateSlideCopy = regexp.MustCompile(`(?i)notesSlide|chart|package|oleObject|embeddings`)
var nestedSlideCopy = regexp.MustCompile(`(?i)package|oleObject|workbook|embeddings|xlsx`)

func (c *slideCopies) copyName(original string) (string, error) {
	m := numberedOfficePart.FindStringSubmatch(path.Base(original))
	if m == nil {
		return "", bad("package", "cannot duplicate an unrecognized slide part: %s", original)
	}
	prefix, suffix := path.Join(path.Dir(original), m[1]), m[3]
	if m[1] == "" {
		return "", bad("package", "cannot duplicate an unrecognized slide part: %s", original)
	}
	var highest int
	for _, name := range c.pkg.partNames {
		stem, found := strings.CutPrefix(name, prefix)
		if !found {
			continue
		}
		number, found := strings.CutSuffix(stem, suffix)
		if n, err := strconv.Atoi(number); found && err == nil && n < 1_000_000_000 {
			highest = max(highest, n)
		}
	}
	var name string
	for n := highest + 1; ; n++ {
		name = prefix + strconv.Itoa(n) + suffix
		if c.pkg.parts[name] == nil && c.pkg.parts[slideRelName(name)] == nil {
			return name, nil
		}
	}
}

func (c *slideCopies) duplicate(original, destination string) error {
	mapped := map[string]string{}
	var owners []string
	var discover func(string, string, int) error
	discover = func(source, target string, depth int) error {
		if depth >= maxXMLDepth {
			return bad("package", "too many nested slide relationships")
		}
		if err := c.add(target, c.pkg.parts[source]); err != nil {
			return err
		}
		mapped[source] = target
		owners = append(owners, source)
		if contentType := c.types[source]; contentType != "" {
			c.addedTypes.WriteString(`<Override xmlns="http://schemas.openxmlformats.org/package/2006/content-types"`)
			appendXMLAttribute(&c.addedTypes, "PartName", "/"+target)
			appendXMLAttribute(&c.addedTypes, "ContentType", contentType)
			c.addedTypes.WriteString("/>")
		}
		rels, err := c.pkg.relationshipList(source)
		if err != nil {
			return err
		}
		copyType := nestedSlideCopy
		if depth == 0 {
			copyType = immediateSlideCopy
		}
		for _, rel := range rels {
			if !copyType.MatchString(rel.kind) {
				continue
			}
			part, err := followPart(source, rel)
			if err != nil {
				return err
			}
			if c.pkg.parts[part] != nil && mapped[part] == "" {
				name, err := c.copyName(part)
				if err != nil {
					return err
				}
				if err := discover(part, name, depth+1); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := discover(original, destination, 0); err != nil {
		return err
	}
	for _, owner := range owners {
		if err := c.copyRelationships(owner, mapped[owner], mapped); err != nil {
			return err
		}
	}
	return nil
}

func slideRelName(owner string) string {
	return path.Join(path.Dir(owner), "_rels", path.Base(owner)+".rels")
}

func (c *slideCopies) copyRelationships(original, clone string, mapped map[string]string) error {
	rels, err := c.pkg.relationshipList(original)
	if err != nil || len(rels) == 0 {
		return err
	}
	var content bytes.Buffer
	content.WriteString(`<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">`)
	for _, rel := range rels {
		part, err := followPart(original, rel)
		if err != nil {
			return err
		}
		if newTarget := mapped[part]; newTarget != "" {
			rel.target, err = filepath.Rel(path.Dir(clone), newTarget)
			if err != nil {
				return err
			}
			rel.target = filepath.ToSlash(rel.target)
		}
		appendRelationship(&content, false, rel)
	}
	content.WriteString("</Relationships>")
	return c.add(slideRelName(clone), memoryOfficePart(content.Bytes()))
}

func appendRelationship(out *bytes.Buffer, declareNamespace bool, rel relationship) {
	out.WriteString("<Relationship")
	if declareNamespace {
		// The enclosing document may use a prefixed package namespace.
		appendXMLAttribute(out, "xmlns", "http://schemas.openxmlformats.org/package/2006/relationships")
	}
	appendXMLAttribute(out, "Id", rel.id)
	appendXMLAttribute(out, "Type", rel.kind)
	appendXMLAttribute(out, "Target", rel.target)
	if rel.mode != "" && rel.mode != "Internal" {
		appendXMLAttribute(out, "TargetMode", rel.mode)
	}
	out.WriteString("/>")
}

func appendXMLAttribute(out *bytes.Buffer, name, value string) {
	out.WriteByte(' ')
	out.WriteString(name)
	out.WriteString(`="`)
	xml.EscapeText(out, []byte(value))
	out.WriteByte('"')
}
