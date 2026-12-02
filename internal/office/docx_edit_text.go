package office

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

func wordEditablePart(name string) bool {
	return name == wordMain || name == "word/footnotes.xml" || name == "word/endnotes.xml" || wordSectionPart.MatchString(name)
}

func (edit *wordEdit) replace(settings json.RawMessage) error {
	var args struct {
		Find, With      string
		Regex, BodyOnly bool
	}
	if err := json.Unmarshal(settings, &args); err != nil {
		return err
	}
	pattern := args.Find
	if !args.Regex {
		pattern = regexp.QuoteMeta(pattern)
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return err
	}
	for _, name := range edit.pkg.partNames {
		if !wordEditablePart(name) || args.BodyOnly && name != wordMain {
			continue
		}
		doc, err := edit.document(name)
		if err != nil {
			return err
		}
		for _, paragraph := range doc.root.descendants("p") {
			if replaceWordParagraph(paragraph, re, args.With) {
				edit.mark(name)
			}
		}
	}
	return nil
}

type wordTextSpan struct {
	node       *wordEditNode
	start, end int
}

func wordParagraphSpans(paragraph *wordEditNode) (string, []wordTextSpan) {
	var joined strings.Builder
	var spans []wordTextSpan
	paragraph.visit(func(node *wordEditNode) {
		if !node.parent.is("r") {
			return
		}
		var value string
		switch {
		case node.is("t"):
			value = node.text()
		case node.is("tab"):
			value = "\t"
		case node.is("br"), node.is("cr"):
			value = "\n"
		default:
			return
		}
		p := node.parent
		for p != nil && !p.is("p") {
			if p.is("del") || p.is("moveFrom") {
				return
			}
			p = p.parent
		}
		if p == paragraph {
			start := joined.Len()
			joined.WriteString(value)
			spans = append(spans, wordTextSpan{node, start, joined.Len()})
		}
	})
	return joined.String(), spans
}

func replaceWordParagraph(paragraph *wordEditNode, re *regexp.Regexp, with string) bool {
	joined, spans := wordParagraphSpans(paragraph)
	matches := re.FindAllStringSubmatchIndex(joined, -1)
	if len(matches) == 0 {
		return false
	}
	ns := paragraph.name.Space
	if len(spans) == 0 {
		run := newWordEditNode(ns, "r")
		text := newWordEditNode(ns, "t")
		run.add(text)
		paragraph.add(run)
		spans = append(spans, wordTextSpan{text, 0, 0})
	}
	if last := spans[len(spans)-1].node; !last.is("t") {
		text := newWordEditNode(ns, "t")
		last.parent.insert(last.position()+1, text)
		spans = append(spans, wordTextSpan{text, len(joined), len(joined)})
	}
	// Reverse order keeps earlier offsets stable even after changing the length.
	for _, match := range slices.Backward(matches) {
		start, end := match[0], match[1]
		first, _ := slices.BinarySearchFunc(spans, start, func(span wordTextSpan, at int) int {
			if span.end <= at {
				return -1
			}
			return 1
		})
		first = min(first, len(spans)-1)
		for i := first; i == first || i < len(spans) && spans[i].start < end; i++ {
			span := spans[i]
			if i != first && span.end <= start {
				continue
			}
			replacement := ""
			if i == first {
				replacement = expandWordReplacement(with, joined, match)
			}
			if span.node.is("t") {
				value := span.node.text()
				before := min(len(value), max(0, start-span.start))
				after := min(len(value), max(0, end-span.start))
				value = value[:before] + replacement + value[after:]
				span.node.replaceText(value, strings.TrimSpace(value) != value)
			} else {
				text := newWordEditNode(ns, "t")
				text.replaceText(replacement, true)
				span.node.parent.insert(span.node.position(), text)
				if end > span.start {
					span.node.remove()
				}
			}
		}
	}
	return true
}

var wordReplaceGroup = regexp.MustCompile(`\$(\$|&|[1-9][0-9]?)`)

func expandWordReplacement(with, value string, match []int) string {
	return wordReplaceGroup.ReplaceAllStringFunc(with, func(placeholder string) string {
		switch placeholder {
		case "$$":
			return "$"
		case "$&":
			return value[match[0]:match[1]]
		default:
			number, _ := strconv.Atoi(placeholder[1:])
			group := 2 * number
			if group < len(match) && match[group] >= 0 {
				return value[match[group]:match[group+1]]
			}
			return ""
		}
	})
}

func (edit *wordEdit) setField(settings json.RawMessage) error {
	var args struct {
		Match string
		Value json.RawMessage
	}
	if err := json.Unmarshal(settings, &args); err != nil {
		return err
	}
	re, err := regexp.Compile(args.Match)
	if err != nil {
		return err
	}
	value := wordOperationText(args.Value)
	any := false
	for _, name := range edit.pkg.partNames {
		if !wordEditablePart(name) {
			continue
		}
		doc, err := edit.document(name)
		if err != nil {
			return err
		}
		hit := false
		for _, field := range doc.root.descendants("fldSimple") {
			if !re.MatchString(field.wordAttribute("instr")) {
				continue
			}
			var properties *wordEditNode
			runs := field.descendants("r")
			if len(runs) > 0 {
				if style := runs[0].child("rPr"); style != nil {
					properties = style.clone()
				}
			}
			field.children = nil
			field.add(wordRun(field.name.Space, properties, value))
			hit = true
		}
		if setComplexWordFields(doc.root, re, value) || hit {
			edit.mark(name)
			any = true
		}
	}
	if !any {
		return fmt.Errorf("no field instruction matches /%s/", args.Match)
	}
	return nil
}

func setComplexWordFields(root *wordEditNode, re *regexp.Regexp, value string) bool {
	var hit, inResult, first bool
	depth := 0
	root.visit(func(node *wordEditNode) {
		switch {
		case node.is("instrText"):
			if depth == 0 && re.MatchString(node.text()) {
				depth, inResult, first = 1, false, true
			}
		case depth == 0:
		case node.is("fldChar"):
			switch node.wordAttribute("fldCharType") {
			case "begin":
				depth++
			case "end":
				depth--
			case "separate":
				if depth == 1 {
					inResult = true
				}
			}
		case inResult && node.is("r"):
			for i, text := range node.descendants("t") {
				if first && i == 0 {
					text.replaceText(value, strings.TrimSpace(value) != value)
				} else {
					text.replaceText("", false)
				}
			}
			first, hit = false, true
		}
	})
	return hit
}
