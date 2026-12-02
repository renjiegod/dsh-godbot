package office

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const (
	presentationMain     = "ppt/presentation.xml"
	emuPerInch           = 914400
	presentationNS       = "http://schemas.openxmlformats.org/presentationml/2006/main"
	drawingNS            = "http://schemas.openxmlformats.org/drawingml/2006/main"
	strictPresentationNS = "http://purl.oclc.org/ooxml/presentationml/main"
	strictDrawingNS      = "http://purl.oclc.org/ooxml/drawingml/main"
)

var (
	presentationTheme = regexp.MustCompile(`^ppt/theme/theme[0-9]+\.xml$`)
	slideNumberNote   = regexp.MustCompile(`(?i)^(slide number|[0-9]+)$`)
)

type presentationInventory struct {
	SlideSize  presentationSize  `json:"slideSize"`
	ThemeFonts presentationFonts `json:"themeFonts"`
	Slides     []any             `json:"slides"`
}

type presentationSize struct {
	CX *float64 `json:"cx"`
	CY *float64 `json:"cy"`
}

type presentationFonts struct {
	Major string `json:"major,omitempty"`
	Minor string `json:"minor,omitempty"`
}

type slideDescription struct {
	Position int          `json:"position"`
	Part     string       `json:"part"`
	SlideID  *string      `json:"sldId"`
	Layout   *string      `json:"layout,omitempty"`
	Hidden   bool         `json:"hidden,omitempty"`
	Notes    string       `json:"notes,omitempty"`
	Shapes   []slideShape `json:"shapes"`
}

type missingSlide struct {
	Position int    `json:"position"`
	Part     string `json:"part"`
	Missing  bool   `json:"missing"`
}

type slideShape struct {
	ID          *string           `json:"id,omitempty"`
	Name        *string           `json:"name,omitempty"`
	Kind        string            `json:"kind"`
	Placeholder *slidePlaceholder `json:"placeholder,omitempty"`
	Box         *slideBox         `json:"box,omitempty"`
	Media       string            `json:"media,omitempty"`
	Text        []slideParagraph  `json:"text,omitempty"`
	InGroup     *string           `json:"inGroup,omitempty"`
}

type slidePlaceholder struct {
	Type string  `json:"type"`
	Idx  *string `json:"idx"`
}

type slideBox struct {
	X *float64 `json:"x"`
	Y *float64 `json:"y"`
	W *float64 `json:"w"`
	H *float64 `json:"h"`
}

type slideParagraph struct {
	Text string     `json:"text"`
	Runs []slideRun `json:"runs"`
}

type slideRun struct {
	Text string   `json:"text"`
	Font *string  `json:"font,omitempty"`
	Size *float64 `json:"size,omitempty"`
}

func pptxInventory(pkg *documentPackage, filter []string) (presentationInventory, error) {
	root, err := pkg.xml(presentationMain)
	if err != nil {
		return presentationInventory{}, err
	}
	size := firstSlideElement(root, 'p', "sldSz")
	out := presentationInventory{
		SlideSize: presentationSize{CX: finiteNumber(numericAttribute(size, "cx") / emuPerInch), CY: finiteNumber(numericAttribute(size, "cy") / emuPerInch)},
		Slides:    []any{},
	}
	for _, part := range pkg.partNames {
		if presentationTheme.MatchString(part) {
			theme, err := pkg.xml(part)
			if err != nil {
				return presentationInventory{}, err
			}
			out.ThemeFonts = presentationFonts{Major: themeTypeface(theme, "majorFont"), Minor: themeTypeface(theme, "minorFont")}
			break
		}
	}
	refs, err := presentationParts(pkg, root)
	if err != nil {
		return presentationInventory{}, err
	}
	for index, ref := range refs {
		position, part := index+1, ref.part
		if len(filter) > 0 && !slices.Contains(filter, strconv.Itoa(position)) && !slices.Contains(filter, part) {
			continue
		}
		if pkg.parts[part] == nil {
			out.Slides = append(out.Slides, missingSlide{Position: position, Part: part, Missing: true})
			continue
		}
		result, err := describeSlide(pkg, part)
		if err != nil {
			return presentationInventory{}, err
		}
		result.Position, result.Part, result.SlideID = position, part, ref.id
		out.Slides = append(out.Slides, result)
	}
	return out, nil
}

type slideReference struct {
	part string
	id   *string
}

func presentationParts(pkg *documentPackage, root *element) ([]slideReference, error) {
	rels, err := pkg.relationships(presentationMain)
	if err != nil {
		return nil, err
	}
	ids := orXML(firstSlideElement(root, 'p', "sldIdLst"), root)
	var refs []slideReference
	for _, ref := range ids.children("sldId") {
		if !slideElement(ref, 'p', "sldId") {
			continue
		}
		part, err := followPart(presentationMain, rels[stringOr(ref.relationshipAttr("id"), "")])
		if err != nil {
			return nil, err
		}
		if part != "" {
			refs = append(refs, slideReference{part: part, id: ref.attribute("", "id")})
		}
	}
	return refs, nil
}

func describeSlide(pkg *documentPackage, part string) (slideDescription, error) {
	root, err := pkg.xml(part)
	if err != nil {
		return slideDescription{}, err
	}
	rels, err := pkg.relationshipList(part)
	if err != nil {
		return slideDescription{}, err
	}
	var out slideDescription
	out.Hidden = root.value("show") == "0"
	out.Notes, err = slideNotes(pkg, part, rels)
	if err != nil {
		return slideDescription{}, err
	}
	slide := slideRead{part: part, rels: rels}
	layout, err := relatedSlidePart(part, rels, "slideLayout")
	if err != nil {
		return slideDescription{}, err
	}
	if layout != "" {
		slide.layout, err = pkg.xml(layout)
		if err != nil {
			return slideDescription{}, err
		}
		out.Layout = slideAttribute(firstSlideElement(slide.layout, 'p', "cSld"), "name")
		layoutRels, err := pkg.relationshipList(layout)
		if err != nil {
			return slideDescription{}, err
		}
		master, err := relatedSlidePart(layout, layoutRels, "slideMaster")
		if err != nil {
			return slideDescription{}, err
		}
		if pkg.parts[master] != nil {
			slide.master, err = pkg.xml(master)
			if err != nil {
				return slideDescription{}, err
			}
		}
	}
	tree := firstSlideElement(orXML(firstSlideElement(root, 'p', "cSld"), root), 'p', "spTree")
	out.Shapes = []slideShape{}
	if err := slide.addShapes(tree, nil, nil, &out.Shapes); err != nil {
		return slideDescription{}, err
	}
	return out, nil
}

type slideRead struct {
	part   string
	rels   []relationship
	layout *element
	master *element
}

func (slide slideRead) addShapes(tree *element, groups []*element, groupName *string, out *[]slideShape) error {
	for _, shape := range tree.children("") {
		if !slideElement(shape, 'p', shape.name) {
			continue
		}
		var kind string
		switch shape.name {
		case "sp":
			kind = "shape"
			if strings.TrimSpace(*shape.text()) != "" {
				kind = "text"
			}
		case "grpSp":
			kind = "group"
		case "pic":
			kind = "picture"
		case "cxnSp":
			kind = "connector"
		case "graphicFrame":
			uri := stringOr(slideAttribute(firstSlideElement(shape, 'a', "graphicData"), "uri"), "")
			switch {
			case strings.Contains(uri, "chart"):
				kind = "chart"
			case strings.Contains(uri, "table"):
				kind = "table"
			default:
				kind = "frame"
			}
		default:
			continue
		}
		attributes := slideChild(shapeProperties(shape), 'p', "cNvPr")
		entry := slideShape{ID: slideAttribute(attributes, "id"), Name: slideAttribute(attributes, "name"), Kind: kind,
			Placeholder: placeholderOf(shape), Box: slide.resolveBox(shape, groups), Text: slideShapeText(shape), InGroup: groupName}
		if kind == "picture" {
			blip := firstSlideElement(shape, 'a', "blip")
			if id := blip.relationshipAttr("embed"); id != nil {
				for _, rel := range slide.rels {
					if rel.id == *id {
						target, err := followPart(slide.part, rel)
						if err != nil {
							return err
						}
						entry.Media = target
					}
				}
			}
		}
		*out = append(*out, entry)
		if kind == "group" {
			// The outer group name labels all descendants in the flattened roster.
			nextName := entry.Name
			if len(groups) != 0 {
				nextName = groupName
			}
			if err := slide.addShapes(shape, append(groups, shape), nextName, out); err != nil {
				return err
			}
		}
	}
	return nil
}

func shapeProperties(shape *element) *element {
	for _, name := range []string{"nvSpPr", "nvPicPr", "nvGrpSpPr", "nvCxnSpPr", "nvGraphicFramePr"} {
		if child := slideChild(shape, 'p', name); child != nil {
			return child
		}
	}
	return shape
}

func placeholderOf(shape *element) *slidePlaceholder {
	properties := slideChild(shapeProperties(shape), 'p', "nvPr")
	placeholder := slideChild(orXML(properties, shape), 'p', "ph")
	if placeholder == nil {
		return nil
	}
	return &slidePlaceholder{Type: stringOr(placeholder.attribute("", "type"), "body"), Idx: placeholder.attribute("", "idx")}
}

func slideShapeText(shape *element) []slideParagraph {
	var paragraphs []slideParagraph
	for _, paragraph := range slideChild(shape, 'p', "txBody").children("p") {
		if !slideElement(paragraph, 'a', "p") {
			continue
		}
		item := slideParagraph{Text: *paragraph.text(), Runs: []slideRun{}}
		paragraph.each("r", func(run *element) {
			if !slideElement(run, 'a', "r") {
				return
			}
			properties := firstSlideElement(run, 'a', "rPr")
			font := slideAttribute(firstSlideElement(orXML(properties, run), 'a', "latin"), "typeface")
			size := numericAttribute(properties, "sz") / 100
			entry := slideRun{Text: *run.text(), Font: font}
			if size != 0 {
				entry.Size = finiteNumber(size)
			}
			item.Runs = append(item.Runs, entry)
		})
		if item.Text != "" || len(item.Runs) != 0 {
			paragraphs = append(paragraphs, item)
		}
	}
	return paragraphs
}

func themeTypeface(root *element, kind string) string {
	font := ""
	root.each(kind, func(node *element) {
		if font == "" && slideElement(node, 'a', kind) {
			font = stringOr(slideAttribute(firstSlideElement(node, 'a', "latin"), "typeface"), "")
		}
	})
	return font
}

func slideNotes(pkg *documentPackage, part string, rels []relationship) (string, error) {
	notes, err := relatedSlidePart(part, rels, "notesSlide")
	if err != nil || pkg.parts[notes] == nil {
		return "", err
	}
	doc, err := pkg.xml(notes)
	if err != nil {
		return "", err
	}
	var text []string
	doc.each("sp", func(shape *element) {
		if !slideElement(shape, 'p', "sp") {
			return
		}
		line := strings.TrimSpace(*shape.text())
		if line != "" && !slideNumberNote.MatchString(line) {
			text = append(text, line)
		}
	})
	return strings.Join(text, " "), nil
}

func relatedSlidePart(part string, rels []relationship, kind string) (string, error) {
	for _, rel := range rels {
		if strings.HasSuffix(rel.kind, "/"+kind) && rel.mode != "External" {
			return followPart(part, rel)
		}
	}
	return "", nil
}
