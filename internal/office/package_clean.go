package office

import (
	"bytes"
	"io"
	"path"
	"strings"
)

var officeContentRelationships = map[string]bool{
	"image": true, "media": true, "video": true, "audio": true,
	"chart": true, "oleObject": true, "package": true, "diagramData": true,
	"diagramLayout": true, "diagramColors": true, "diagramQuickStyle": true,
	"drawing": true, "hyperlink": true,
}

type cleanReport struct {
	Removed []string `json:"removed"`
	Check   *int     `json:"check,omitempty"`
	File    string   `json:"file,omitempty"`
}

func planOfficeClean(pkg *documentPackage, dryRun bool) (cleanReport, map[string]map[string]relationship, error) {
	edges, err := reachableOfficeRelationships(pkg)
	if err != nil {
		return cleanReport{}, nil, err
	}
	listed := map[string]bool{}
	if pkg.parts[presentationMain] != nil {
		main, err := pkg.xml(presentationMain)
		if err != nil {
			return cleanReport{}, nil, err
		}
		refs, err := presentationParts(pkg, main)
		if err != nil {
			return cleanReport{}, nil, err
		}
		for _, item := range refs {
			listed[item.part] = true
		}
	}
	out := cleanReport{Removed: []string{}}
	removed := map[string]bool{}
	for _, name := range pkg.partNames {
		if knownSlidePart.MatchString(name) && !listed[name] {
			out.Removed = append(out.Removed, name)
			removed[name] = true
		}
	}
	reachable := map[string]bool{"[Content_Types].xml": true}
	queue := []string{""}
	for len(queue) > 0 {
		owner := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		for _, rel := range edges[owner] {
			if rel.mode == "External" {
				continue
			}
			target := checkTarget(owner, rel)
			if !reachable[target] && pkg.parts[target] != nil && (dryRun || !removed[target]) {
				reachable[target] = true
				queue = append(queue, target)
			}
		}
	}
	for _, name := range pkg.partNames {
		if !reachable[name] && !removed[name] && !strings.HasSuffix(name, ".rels") {
			out.Removed = append(out.Removed, name)
		}
	}
	return out, edges, nil
}

func cleanOffice(pkg *documentPackage, opts options, source string) (cleanReport, error) {
	out, edges, err := planOfficeClean(pkg, opts.dryRun)
	if err != nil || opts.dryRun {
		return out, err
	}
	target := opts.output
	if opts.inPlace {
		target = source
	}
	if target == "" {
		return cleanReport{}, bad("usage", "an edit writes to -o <file> or --in-place")
	}
	updated, err := applyOfficeClean(pkg, out.Removed, edges)
	if err != nil {
		return cleanReport{}, err
	}
	report, err := inspectPackage(updated)
	if err != nil {
		return cleanReport{}, err
	}
	if err := writeOfficeReplacement(target, updated); err != nil {
		return cleanReport{}, err
	}
	checks := len(report.Findings)
	out.Check, out.File = &checks, target
	return out, nil
}

func applyOfficeClean(pkg *documentPackage, removed []string, edges map[string]map[string]relationship) (*documentPackage, error) {
	edits := make(map[string][]byte, len(removed))
	for _, name := range removed {
		switch name {
		case presentationMain, "word/document.xml", "xl/workbook.xml":
			return nil, bad("package", "clean would remove an unlinked document: %s", name)
		}
		edits[name] = nil
	}
	for _, name := range pkg.partNames {
		if !strings.HasSuffix(name, ".rels") {
			continue
		}
		owner := checkRelationshipSource(name)
		ownerEdit, changed := edits[owner]
		if changed && ownerEdit == nil || (owner != "" && pkg.parts[owner] == nil) {
			edits[name] = nil
			continue
		}
		rels := edges[owner]
		rewrite, err := removeOfficeListItems(pkg.parts[name], "Relationship", func(node *xmlOffsets) bool {
			if node.attribute("TargetMode") == "External" {
				return false
			}
			rel, keeps := rels[node.attribute("Id")]
			if !keeps {
				return true
			}
			target := checkTarget(owner, rel)
			targetEdit, changed := edits[target]
			return changed && targetEdit == nil || pkg.parts[target] == nil
		})
		if err != nil {
			return nil, bad("xml", "%s: %v", name, err)
		}
		if rewrite != nil {
			edits[name] = rewrite
		}
	}
	const manifest = "[Content_Types].xml"
	rewrite, err := removeOfficeListItems(pkg.parts[manifest], "Override", func(node *xmlOffsets) bool {
		name := strings.TrimPrefix(node.attribute("PartName"), "/")
		content, changed := edits[name]
		return changed && content == nil || pkg.parts[name] == nil
	})
	if err != nil {
		return nil, bad("xml", "%s: %v", manifest, err)
	}
	if rewrite != nil {
		edits[manifest] = rewrite
	}
	return withOfficeEdits(pkg, edits), nil
}

func removeOfficeListItems(part *documentPart, kind string, drop func(*xmlOffsets) bool) ([]byte, error) {
	source, err := readOfficeXMLPart(part)
	if err != nil {
		return nil, err
	}
	root, err := indexOfficeXML(source)
	if err != nil {
		return nil, err
	}
	var edits []xmlWhitespaceEdit
	for _, node := range root.children {
		if node.name.Local == kind && drop(node) {
			edits = append(edits, xmlWhitespaceEdit{start: node.start, end: node.end})
		}
	}
	if len(edits) == 0 {
		return nil, nil
	}
	return applyOfficeXMLEdits(source, edits)
}

func reachableOfficeRelationships(pkg *documentPackage) (map[string]map[string]relationship, error) {
	result := map[string]map[string]relationship{}
	for _, name := range pkg.partNames {
		if !strings.HasSuffix(name, ".rels") {
			continue
		}
		root, err := pkg.xml(name)
		if err != nil {
			continue // The frozen package model uses an empty relation map here.
		}
		owner := checkRelationshipSource(name)
		rels := map[string]relationship{}
		for _, item := range root.children("Relationship") {
			id := item.value("Id")
			rels[id] = relationship{id: id, target: item.value("Target"), mode: item.value("TargetMode"), kind: item.value("Type")}
		}
		var content []byte
		loaded := false
		if part := pkg.parts[owner]; part != nil {
			for id, rel := range rels {
				if rel.mode != "" && rel.mode != "Internal" || !officeContentRelationships[path.Base(rel.kind)] {
					continue
				}
				if !loaded {
					content, err = readOfficeXMLPart(part)
					if err != nil {
						return nil, err
					}
					loaded = true
				}
				if !bytes.Contains(content, []byte("\""+id+"\"")) && !bytes.Contains(content, []byte("'"+id+"'")) {
					delete(rels, id)
				}
			}
		}
		result[owner] = rels
	}
	return result, nil
}

func readOfficeXMLPart(part *documentPart) ([]byte, error) {
	if part.size > maxXMLBytes {
		return nil, bad("package", "part exceeds the XML analysis limit")
	}
	reader, err := part.open()
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	data, err := io.ReadAll(io.LimitReader(reader, int64(part.size)+1))
	if err != nil {
		return nil, err
	}
	if uint64(len(data)) != part.size {
		return nil, bad("package", "package part size changed during XML analysis")
	}
	return data, nil
}
