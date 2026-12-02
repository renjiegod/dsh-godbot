package office

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf16"

	"github.com/dlclark/regexp2/v2"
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
	re, err := compileWordRegex(args.Find, !args.Regex)
	if err != nil {
		return err
	}
	template, err := compileWordReplacement(args.With)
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
			found, err := replaceWordParagraph(paragraph, re, template, &edit.regex)
			if err != nil {
				return err
			}
			if found {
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

func wordParagraphSpans(paragraph *wordEditNode) ([]uint16, []wordTextSpan) {
	var joined []uint16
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
			start := len(joined)
			joined = append(joined, utf16.Encode([]rune(value))...)
			spans = append(spans, wordTextSpan{node, start, len(joined)})
		}
	})
	return joined, spans
}

func replaceWordParagraph(paragraph *wordEditNode, re *regexp2.Regexp, template []wordReplacementPart, budget *wordRegexBudget) (bool, error) {
	joined, spans := wordParagraphSpans(paragraph)
	matches, err := budget.replacements(re, joined, template)
	if err != nil || len(matches) == 0 {
		return false, err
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
	type pendingText struct {
		value    []uint16
		preserve bool
	}
	values := map[*wordEditNode]pendingText{}
	// Reverse order keeps earlier offsets stable even after changing the length.
	for _, match := range slices.Backward(matches) {
		start, end := match.start, match.end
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
			var replacement []uint16
			if i == first {
				replacement = match.text
			}
			if span.node.is("t") {
				current, done := values[span.node]
				if !done {
					current.value = joined[span.start:span.end]
				}
				before := min(len(current.value), max(0, start-span.start))
				after := min(len(current.value), max(0, end-span.start))
				cost := before + len(replacement) + len(current.value) - after
				budget.units += cost
				if cost > wordMaxTextUnits || budget.units > wordRegexTotalUnits {
					return false, errWordRegexBudget
				}
				value := make([]uint16, 0, cost)
				value = append(value, current.value[:before]...)
				value = append(value, replacement...)
				value = append(value, current.value[after:]...)
				values[span.node] = pendingText{value, current.preserve || wordOuterSpace(value)}
			} else {
				text := newWordEditNode(ns, "t")
				text.replaceText(string(utf16.Decode(replacement)), true)
				span.node.parent.insert(span.node.position(), text)
				if end > span.start {
					span.node.remove()
				}
			}
		}
	}
	for node, state := range values {
		node.replaceText(string(utf16.Decode(state.value)), state.preserve)
	}
	return true, budget.check()
}

func wordOuterSpace(value []uint16) bool {
	space := func(ch uint16) bool {
		return ch == 0xfeff || ch != 0x85 && unicode.IsSpace(rune(ch))
	}
	return len(value) != 0 && (space(value[0]) || space(value[len(value)-1]))
}

func (edit *wordEdit) setField(settings json.RawMessage) error {
	var args struct {
		Match string
		Value json.RawMessage
	}
	if err := json.Unmarshal(settings, &args); err != nil {
		return err
	}
	re, err := compileWordRegex(args.Match, false)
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
			matched, err := edit.regex.contains(re, field.wordAttribute("instr"))
			if err != nil {
				return err
			}
			if !matched {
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
		changed, err := setComplexWordFields(doc.root, re, value, &edit.regex)
		if err != nil {
			return err
		}
		if changed || hit {
			edit.mark(name)
			any = true
		}
	}
	if !any {
		return fmt.Errorf("no field instruction matches /%s/", args.Match)
	}
	return nil
}

func setComplexWordFields(root *wordEditNode, re *regexp2.Regexp, value string, budget *wordRegexBudget) (bool, error) {
	var hit, inResult, first bool
	var matchErr error
	depth := 0
	root.visit(func(node *wordEditNode) {
		if matchErr != nil {
			return
		}
		switch {
		case node.is("instrText"):
			if depth == 0 {
				var matched bool
				matched, matchErr = budget.contains(re, node.text())
				if matched {
					depth, inResult, first = 1, false, true
				}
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
	return hit, matchErr
}
