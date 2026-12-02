package office

import (
	"math"
	"strconv"
)

type slideGeometry struct{ x, y, cx, cy float64 }

func (slide slideRead) resolveBox(shape *element, groups []*element) *slideBox {
	transform := shapeTransform(shape)
	off := firstSlideElement(transform, 'a', "off")
	ext := firstSlideElement(transform, 'a', "ext")
	if off == nil && ext == nil {
		if placeholder := placeholderOf(shape); placeholder != nil {
			if inherited := slide.inheritedTransform(*placeholder); inherited != nil {
				off = firstSlideElement(inherited, 'a', "off")
				ext = firstSlideElement(inherited, 'a', "ext")
				return applySlideTransforms(readGeometry(off, ext), groups)
			}
		}
		return nil
	}
	return applySlideTransforms(readGeometry(off, ext), groups)
}

func (slide slideRead) inheritedTransform(placeholder slidePlaceholder) *element {
	for _, part := range []*element{slide.layout, slide.master} {
		if part == nil {
			continue
		}
		var match *element
		part.each("", func(candidate *element) {
			if match != nil || (!slideElement(candidate, 'p', "sp") && !slideElement(candidate, 'p', "pic")) {
				return
			}
			if p := placeholderOf(candidate); p != nil &&
				p.Type == placeholder.Type && stringOr(p.Idx, "") == stringOr(placeholder.Idx, "") {
				match = candidate
			}
		})
		if transform := shapeTransform(match); transform != nil {
			return transform
		}
	}
	return nil
}

func shapeTransform(shape *element) *element {
	if slideElement(shape, 'p', "graphicFrame") {
		return slideChild(shape, 'p', "xfrm")
	}
	return slideChild(orXML(slideChild(shape, 'p', "spPr"), shape), 'a', "xfrm")
}

func applySlideTransforms(box slideGeometry, groups []*element) *slideBox {
	for _, group := range groups {
		transform := slideChild(orXML(slideChild(group, 'p', "grpSpPr"), group), 'a', "xfrm")
		if transform == nil {
			continue
		}
		geometry := readGeometry(firstSlideElement(transform, 'a', "off"), firstSlideElement(transform, 'a', "ext"))
		child := readGeometry(firstSlideElement(transform, 'a', "chOff"), firstSlideElement(transform, 'a', "chExt"))
		childCX := childExtent(firstSlideElement(transform, 'a', "chExt"), "cx", geometry.cx)
		childCY := childExtent(firstSlideElement(transform, 'a', "chExt"), "cy", geometry.cy)
		sx, sy := geometry.cx/childCX, geometry.cy/childCY
		box = slideGeometry{x: geometry.x + (box.x-child.x)*sx, y: geometry.y + (box.y-child.y)*sy, cx: box.cx * sx, cy: box.cy * sy}
	}
	return &slideBox{X: inInches(box.x), Y: inInches(box.y), W: inInches(box.cx), H: inInches(box.cy)}
}

func readGeometry(offset, extent *element) slideGeometry {
	return slideGeometry{
		x: numericAttribute(offset, "x"), y: numericAttribute(offset, "y"),
		cx: numericAttribute(extent, "cx"), cy: numericAttribute(extent, "cy"),
	}
}

func childExtent(node *element, name string, groupSize float64) float64 {
	if value := stringOr(slideAttribute(node, name), ""); value != "" {
		return spreadsheetNumber(value)
	}
	if groupSize != 0 && !math.IsNaN(groupSize) {
		return groupSize
	}
	return 1
}

func inInches(value float64) *float64 {
	return roundedHundredth(value / emuPerInch)
}

func roundedHundredth(number float64) *float64 {
	if math.IsNaN(number) || math.IsInf(number, 0) {
		return nil
	}
	// JavaScript toFixed rounds an exact half cent away from zero. At two
	// decimal places, binary values can be exact ties only at odd eighths.
	if math.Mod(math.Abs(number), .25) == .125 {
		return finiteNumber(math.Round(number*100) / 100)
	}
	rounded, _ := strconv.ParseFloat(strconv.FormatFloat(number, 'f', 2, 64), 64)
	return finiteNumber(rounded)
}

func finiteNumber(number float64) *float64 {
	if math.IsNaN(number) || math.IsInf(number, 0) {
		return nil
	}
	if number == 0 {
		number = 0
	}
	return &number
}

func numericAttribute(node *element, name string) float64 {
	return spreadsheetNumber(stringOr(slideAttribute(node, name), ""))
}

func slideAttribute(node *element, name string) *string {
	if node == nil {
		return nil
	}
	return node.attribute("", name)
}

func slideElement(node *element, format byte, name string) bool {
	if node == nil || node.name != name {
		return false
	}
	if format == 'p' {
		return node.space == presentationNS || node.space == strictPresentationNS
	}
	return node.space == drawingNS || node.space == strictDrawingNS
}

func slideChild(node *element, format byte, name string) *element {
	for _, child := range node.children(name) {
		if slideElement(child, format, name) {
			return child
		}
	}
	return nil
}

func firstSlideElement(node *element, format byte, name string) *element {
	if slideElement(node, format, name) {
		return node
	}
	for _, child := range node.children("") {
		if match := firstSlideElement(child, format, name); match != nil {
			return match
		}
	}
	return nil
}

func orXML(value, fallback *element) *element {
	if value == nil {
		return fallback
	}
	return value
}
