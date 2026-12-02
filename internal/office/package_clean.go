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

type cleanPreview struct {
	Removed []string `json:"removed"`
}

func previewOfficeClean(pkg *documentPackage) (cleanPreview, error) {
	edges, err := reachableOfficeRelationships(pkg)
	if err != nil {
		return cleanPreview{}, err
	}
	listed := map[string]bool{}
	if pkg.parts[presentationMain] != nil {
		main, err := pkg.xml(presentationMain)
		if err != nil {
			return cleanPreview{}, err
		}
		refs, err := presentationParts(pkg, main)
		if err != nil {
			return cleanPreview{}, err
		}
		for _, item := range refs {
			listed[item.part] = true
		}
	}
	out := cleanPreview{Removed: []string{}}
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
			if !reachable[target] && pkg.parts[target] != nil {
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
	return out, nil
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
					content, err = readCleanPart(part)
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

func readCleanPart(part *documentPart) ([]byte, error) {
	if part.size > maxXMLBytes {
		return nil, bad("package", "part exceeds the relationship analysis limit")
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
		return nil, bad("package", "package part size changed during relationship analysis")
	}
	return data, nil
}
