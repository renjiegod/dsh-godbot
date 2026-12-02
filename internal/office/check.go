package office

import (
	"fmt"
	"io"
	"path"
	"regexp"
	"strings"
)

const officeContentType = "application/vnd.openxmlformats-officedocument."

var (
	knownSlidePart = regexp.MustCompile(`^ppt/slides/slide[0-9]+\.xml$`)
	officeRelTypes = map[string]string{
		"numbering": "wordprocessingml.numbering+xml", "settings": "wordprocessingml.settings+xml",
		"comments": "wordprocessingml.comments+xml", "footnotes": "wordprocessingml.footnotes+xml",
		"endnotes": "wordprocessingml.endnotes+xml", "header": "wordprocessingml.header+xml",
		"footer": "wordprocessingml.footer+xml", "fontTable": "wordprocessingml.fontTable+xml",
		"theme": "theme+xml", "slide": "presentationml.slide+xml", "slideLayout": "presentationml.slideLayout+xml",
		"slideMaster": "presentationml.slideMaster+xml", "notesSlide": "presentationml.notesSlide+xml",
		"notesMaster": "presentationml.notesMaster+xml", "chart": "drawingml.chart+xml",
		"worksheet": "spreadsheetml.worksheet+xml", "sharedStrings": "spreadsheetml.sharedStrings+xml",
		"extendedProperties": "extended-properties+xml", "extended-properties": "extended-properties+xml",
	}
)

type packageFinding struct {
	Rule    string `json:"rule"`
	Part    string `json:"part"`
	Key     string `json:"key"`
	Message string `json:"message"`
}

type checkReport struct {
	Findings []packageFinding `json:"findings"`
}

func (report checkReport) hasFindings() bool { return len(report.Findings) != 0 }

func (report checkReport) printFindings(w io.Writer) {
	for _, finding := range report.Findings {
		fmt.Fprintf(w, "%s: %s\n", finding.Part, finding.Message)
	}
}

func (report *checkReport) add(rule, part, message string, args ...any) {
	message = fmt.Sprintf(message, args...)
	report.Findings = append(report.Findings, packageFinding{Rule: rule, Part: part, Key: rule + "|" + part + "|" + message, Message: message})
}

func checkOffice(name, original string) (checkReport, error) {
	pkg, file, err := openDocument(name)
	if err != nil {
		return checkReport{}, err
	}
	defer file.Close()
	actual, err := inspectPackage(pkg)
	if err != nil || original == "" {
		return actual, err
	}
	baseline, baselineFile, err := openDocument(original)
	if err != nil {
		return checkReport{}, err
	}
	defer baselineFile.Close()
	before, err := inspectPackage(baseline)
	if err != nil {
		return checkReport{}, err
	}
	old := make(map[string]bool, len(before.Findings))
	for _, finding := range before.Findings {
		old[finding.Key] = true
	}
	out := checkReport{Findings: []packageFinding{}}
	for _, finding := range actual.Findings {
		if !old[finding.Key] {
			out.Findings = append(out.Findings, finding)
		}
	}
	return out, nil
}

type packageContentTypes struct {
	defaults  map[string]string
	overrides map[string]string
	order     []string
}

func readContentTypes(root *element) packageContentTypes {
	content := packageContentTypes{defaults: map[string]string{}, overrides: map[string]string{}}
	for _, node := range root.children("") {
		switch node.name {
		case "Default":
			content.defaults[node.value("Extension")] = node.value("ContentType")
		case "Override":
			part := strings.TrimPrefix(node.value("PartName"), "/")
			if _, exists := content.overrides[part]; !exists {
				content.order = append(content.order, part)
			}
			content.overrides[part] = node.value("ContentType")
		}
	}
	return content
}

func (types packageContentTypes) forPart(part string) (string, bool) {
	if value, ok := types.overrides[part]; ok {
		return value, true
	}
	ext := part
	if index := strings.LastIndex(part, "."); index >= 0 {
		ext = part[index+1:]
	}
	value, ok := types.defaults[ext]
	return value, ok
}

type packageRelationships struct {
	order []string
	byID  map[string]relationship
}

func checkRelationshipSource(name string) string {
	if name == "_rels/.rels" {
		return ""
	}
	return path.Dir(path.Dir(name)) + "/" + strings.TrimSuffix(path.Base(name), ".rels")
}

func checkTarget(owner string, value relationship) string {
	if strings.HasPrefix(value.target, "/") {
		return strings.TrimPrefix(value.target, "/")
	}
	return path.Join(path.Dir(owner), value.target)
}

func inspectPackage(pkg *documentPackage) (checkReport, error) {
	out := checkReport{Findings: []packageFinding{}}
	root, err := pkg.xml("[Content_Types].xml")
	if err != nil {
		return out, err
	}
	types := readContentTypes(root)
	docs := make(map[string]*element)
	for _, name := range pkg.partNames {
		if !strings.HasSuffix(name, ".xml") && !strings.HasSuffix(name, ".rels") {
			continue
		}
		if node, err := pkg.xml(name); err == nil {
			docs[name] = node
		} else {
			out.add("malformed-xml", name, "%s", clipUTF16(err.Error(), 200))
		}
	}
	for _, name := range pkg.partNames {
		if _, ok := types.forPart(name); !ok {
			out.add("no-content-type", name, "%s has no Default or Override", name)
		}
	}
	for _, part := range types.order {
		if pkg.parts[part] == nil {
			out.add("override-absent-part", part, "Override names absent part /%s", part)
		}
	}
	rels := make(map[string]packageRelationships)
	var owners []string
	for _, name := range pkg.partNames {
		if !strings.HasSuffix(name, ".rels") || docs[name] == nil {
			continue
		}
		owner := checkRelationshipSource(name)
		record := packageRelationships{byID: map[string]relationship{}}
		owners = append(owners, owner)
		for _, node := range docs[name].children("Relationship") {
			id := stringOr(node.attribute("", "Id"), "null")
			if _, seen := record.byID[id]; seen {
				out.add("duplicate-rel-id", name, "relationship id %s used twice", id)
			} else {
				record.order = append(record.order, id)
			}
			rel := relationship{id: id, target: node.value("Target"), mode: node.value("TargetMode"), kind: node.value("Type")}
			record.byID[id] = rel
			if rel.mode != "External" {
				target := checkTarget(owner, rel)
				if pkg.parts[target] == nil {
					out.add("dangling-rel", name, "%s → %s is absent", id, target)
				}
			}
		}
		rels[owner] = record
	}
	for _, name := range pkg.partNames {
		if strings.HasSuffix(name, ".rels") || docs[name] == nil {
			continue
		}
		docs[name].each("", func(node *element) {
			for _, attribute := range []string{"id", "embed", "link", "dm", "lo", "qs", "cs"} {
				value := stringOr(node.relationshipAttr(attribute), "")
				if _, exists := rels[name].byID[value]; value != "" && !exists {
					out.add("unknown-rel-ref", name, "%s r:%s=\"%s\" has no relationship", officeTag(node), attribute, value)
				}
			}
		})
	}
	for _, owner := range owners {
		for _, id := range rels[owner].order {
			rel := rels[owner].byID[id]
			if rel.mode == "External" {
				continue
			}
			kind := path.Base(rel.kind)
			expected := expectedOfficeType(pkg, kind)
			target := checkTarget(owner, rel)
			actual, present := types.forPart(target)
			if expected != "" && pkg.parts[target] != nil && actual != expected {
				if !present {
					actual = "untyped"
				}
				out.add("wrong-content-type", target, "%s is %s, expected %s for %s", target, actual, expected, kind)
			}
		}
	}
	if pkg.parts[presentationMain] != nil {
		checkPresentationRules(docs, pkg.partNames, rels, &out)
	}
	if pkg.parts[wordMain] != nil {
		checkWordRules(docs, pkg.partNames, &out)
	}
	return out, nil
}

func expectedOfficeType(pkg *documentPackage, kind string) string {
	if suffix := officeRelTypes[kind]; suffix != "" {
		return officeContentType + suffix
	}
	switch kind {
	case "coreProperties", "core-properties":
		return "application/vnd.openxmlformats-package.core-properties+xml"
	case "officeDocument", "document":
		switch {
		case pkg.parts[wordMain] != nil:
			return officeContentType + "wordprocessingml.document.main+xml"
		case pkg.parts[presentationMain] != nil:
			return officeContentType + "presentationml.presentation.main+xml"
		case pkg.parts[workbookPart] != nil:
			return officeContentType + "spreadsheetml.sheet.main+xml"
		}
	case "styles":
		if pkg.parts[wordMain] != nil {
			return officeContentType + "wordprocessingml.styles+xml"
		}
		if pkg.parts[workbookPart] != nil && pkg.parts[presentationMain] == nil {
			return officeContentType + "spreadsheetml.styles+xml"
		}
	}
	return ""
}

var officePrefixes = map[string]string{
	presentationNS: "p", strictPresentationNS: "p", drawingNS: "a", strictDrawingNS: "a",
	wordNamespace: "w", strictWord: "w",
	wordDrawingNamespace: "wp", strictWordDrawingNamespace: "wp",
}

func officeTag(node *element) string {
	if prefix := officePrefixes[node.space]; prefix != "" {
		return prefix + ":" + node.name
	}
	return node.name
}
