package office

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"math"
	"os"
	"strconv"
	"strings"
	"syscall"
)

type wordEditReport struct {
	File    string   `json:"file"`
	Changed []string `json:"changed"`
	Count   int      `json:"count"`
}

type wordEdit struct {
	pkg      *documentPackage
	docs     map[string]wordEditXML
	changed  []string
	dirty    map[string]bool
	metadata map[string]bool
	blocks   map[string]*wordEditNode
	body     *wordEditNode
	regex    wordRegexBudget
}

func editWordDocument(pkg *documentPackage, opts options, source string) (wordEditReport, error) {
	if opts.ops == "" {
		return wordEditReport{}, bad("usage", "docx edit needs --ops <json|@file>")
	}
	target := opts.output
	if opts.inPlace {
		target = source
	}
	if target == "" {
		return wordEditReport{}, bad("usage", "an edit writes to -o <file> or --in-place")
	}
	ops, err := readWordEditOperations(opts.ops)
	if err != nil {
		return wordEditReport{}, err
	}
	edit := &wordEdit{
		pkg: withOfficeEdits(pkg, nil), docs: map[string]wordEditXML{}, dirty: map[string]bool{}, metadata: map[string]bool{},
		blocks: map[string]*wordEditNode{}, changed: []string{},
	}
	main, err := edit.document(wordMain)
	if err != nil {
		return wordEditReport{}, err
	}
	bodies := main.root.descendants("body")
	if len(bodies) == 0 {
		return wordEditReport{}, bad("package", "%s has no Word body", wordMain)
	}
	edit.body = bodies[0]
	paragraphs, tables := 0, 0
	for _, child := range edit.body.children {
		switch {
		case child.is("p"):
			paragraphs++
			edit.blocks["p"+strconv.Itoa(paragraphs)] = child
		case child.is("tbl"):
			tables++
			edit.blocks["t"+strconv.Itoa(tables)] = child
		}
	}
	for i, operation := range ops {
		if err := edit.apply(operation.kind, operation.settings); err != nil {
			return wordEditReport{}, bad("ops", "op %d (%s): %s", i, operation.kind, err)
		}
	}
	edits := make(map[string][]byte, len(edit.changed))
	for _, name := range edit.pkg.partNames {
		if !edit.dirty[name] && !edit.metadata[name] {
			continue
		}
		data, err := edit.docs[name].render()
		if err != nil {
			return wordEditReport{}, err
		}
		if _, err := indexOfficeXML(data); err != nil {
			return wordEditReport{}, bad("xml", "%s: %v", name, err)
		}
		edits[name] = data
	}
	if err := writeOfficeReplacement(target, withOfficeEdits(edit.pkg, edits)); err != nil {
		return wordEditReport{}, err
	}
	return wordEditReport{File: target, Changed: edit.changed, Count: len(ops)}, nil
}

type wordEditOperation struct {
	kind     string
	settings json.RawMessage
}

func readWordEditOperations(spec string) ([]wordEditOperation, error) {
	data := []byte(spec)
	if path, file := strings.CutPrefix(spec, "@"); file {
		handle, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
		if err != nil {
			return nil, err
		}
		defer handle.Close()
		info, err := handle.Stat()
		if err != nil || !info.Mode().IsRegular() {
			return nil, bad("ops", "operations must be a regular JSON file")
		}
		data, err = io.ReadAll(io.LimitReader(handle, maxXMLBytes+1))
		if err != nil {
			return nil, err
		}
	}
	if len(data) > maxXMLBytes {
		return nil, bad("ops", "operations exceed the Office package limit")
	}
	var raw []json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}
	if raw == nil {
		return nil, bad("error", "ops.forEach is not a function")
	}
	var out []wordEditOperation
	for i, item := range raw {
		decoder := json.NewDecoder(bytes.NewReader(item))
		token, err := decoder.Token()
		if err != nil || token != json.Delim('{') {
			return nil, bad("ops", "op %d (?): expected an operation object", i)
		}
		operation := wordEditOperation{kind: "?", settings: item}
		for decoder.More() {
			key, err := decoder.Token()
			if err != nil {
				return nil, err
			}
			var settings json.RawMessage
			if err := decoder.Decode(&settings); err != nil {
				return nil, err
			}
			kind := key.(string)
			if operation.kind == "?" && kind != "o" && kind != "inPlace" {
				operation = wordEditOperation{kind: kind, settings: settings}
			}
		}
		out = append(out, operation)
	}
	return out, nil
}

func (edit *wordEdit) document(name string) (wordEditXML, error) {
	if doc, ok := edit.docs[name]; ok {
		return doc, nil
	}
	part := edit.pkg.parts[name]
	if part == nil {
		return wordEditXML{}, bad("package", "%s missing", name)
	}
	raw, err := readOfficeXMLPart(part)
	if err != nil {
		return wordEditXML{}, err
	}
	doc, err := parseWordEditXML(raw)
	if err != nil {
		return wordEditXML{}, bad("xml", "%s: %v", name, err)
	}
	edit.docs[name] = doc
	return doc, nil
}

func (edit *wordEdit) mark(name string) {
	if !edit.dirty[name] {
		edit.changed = append(edit.changed, name)
		edit.dirty[name] = true
	}
}

func (edit *wordEdit) block(id string) (*wordEditNode, error) {
	block := edit.blocks[id]
	if block == nil || block.parent != edit.body {
		return nil, fmt.Errorf("no block %s", id)
	}
	return block, nil
}

func (edit *wordEdit) apply(kind string, settings json.RawMessage) error {
	switch kind {
	case "replace":
		return edit.replace(settings)
	case "set_cell":
		return edit.setCell(settings)
	case "set_field":
		return edit.setField(settings)
	case "insert":
		return edit.insert(settings)
	case "delete":
		var args struct{ Paragraphs []string }
		if err := json.Unmarshal(settings, &args); err != nil {
			return err
		}
		for _, id := range args.Paragraphs {
			block, err := edit.block(id)
			if err != nil {
				return err
			}
			block.remove()
		}
		edit.mark(wordMain)
		return nil
	case "accept_changes", "reject_changes":
		var enabled bool
		if err := json.Unmarshal(settings, &enabled); err != nil {
			return err
		}
		if !enabled {
			return fmt.Errorf("unknown op {%q:%s}", kind, settings)
		}
		return edit.resolveChanges(kind == "accept_changes")
	case "comment":
		return edit.addComment(settings)
	default:
		return fmt.Errorf("unknown op {%q:%s}", kind, settings)
	}
}

func (edit *wordEdit) insert(settings json.RawMessage) error {
	var args struct {
		Before, After *string
		Style         *string
		Like, Text    string
	}
	if err := json.Unmarshal(settings, &args); err != nil {
		return err
	}
	anchor := args.After
	if anchor == nil {
		anchor = args.Before
	}
	if anchor == nil {
		return fmt.Errorf("no block undefined")
	}
	block, err := edit.block(*anchor)
	if err != nil {
		return err
	}
	at, ns := block.position(), edit.body.name.Space
	if args.Before == nil || *args.Before == "" {
		at++
	}
	var properties *wordEditNode
	if (args.Style != nil && *args.Style != "") || args.Like != "" {
		style := "Normal"
		if args.Style != nil {
			style = *args.Style
		} else {
			base, err := edit.block(args.Like)
			if err != nil {
				return err
			}
			if val := base.child("pPr").child("pStyle").wordAttribute("val"); val != "" {
				style = val
			}
		}
		properties = newWordEditNode(ns, "pPr")
		properties.add(newWordEditNode(ns, "pStyle", xml.Attr{
			Name: xml.Name{Space: "w", Local: "val"}, Value: style,
		}))
	}
	edit.body.insert(at, wordParagraph(ns, properties, nil, args.Text))
	edit.mark(wordMain)
	return nil
}

func (edit *wordEdit) setCell(settings json.RawMessage) error {
	var args struct {
		Table, Row, Col int
		Text            json.RawMessage
	}
	if err := json.Unmarshal(settings, &args); err != nil {
		return err
	}
	block, err := edit.block("t" + strconv.Itoa(args.Table))
	if err != nil {
		return err
	}
	rows := block.elements("tr")
	var cells []*wordEditNode
	if args.Row >= 1 && args.Row <= len(rows) {
		cells = rows[args.Row-1].elements("tc")
	}
	if args.Col < 1 || args.Col > len(cells) {
		return fmt.Errorf("no cell r%dc%d in t%d", args.Row, args.Col, args.Table)
	}
	cell := cells[args.Col-1]
	paragraphs := cell.elements("p")
	var pPr, rPr *wordEditNode
	if len(paragraphs) > 0 {
		if properties := paragraphs[0].child("pPr"); properties != nil {
			pPr = properties.clone()
		}
		runs := paragraphs[0].descendants("r")
		if len(runs) > 0 {
			if properties := runs[0].child("rPr"); properties != nil {
				rPr = properties.clone()
			}
		}
	}
	for _, para := range paragraphs {
		para.remove()
	}
	cell.add(wordParagraph(cell.name.Space, pPr, rPr, wordOperationText(args.Text)))
	edit.mark(wordMain)
	return nil
}

func wordOperationText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return "undefined"
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return "undefined"
	}
	return stringifyWordValue(value)
}

func stringifyWordValue(value any) string {
	switch value := value.(type) {
	case nil:
		return "null"
	case string:
		return value
	case bool:
		return strconv.FormatBool(value)
	case json.Number:
		number, _ := value.Float64()
		switch {
		case number == 0:
			return "0"
		case math.IsInf(number, 1):
			return "Infinity"
		case math.IsInf(number, -1):
			return "-Infinity"
		case math.Abs(number) >= 1e21 || math.Abs(number) < 1e-6:
			out := strconv.FormatFloat(number, 'e', -1, 64)
			out = strings.Replace(out, "e-0", "e-", 1)
			return strings.Replace(out, "e+0", "e+", 1)
		default:
			return strconv.FormatFloat(number, 'f', -1, 64)
		}
	case []any:
		parts := make([]string, len(value))
		for i, item := range value {
			if item != nil {
				parts[i] = stringifyWordValue(item)
			}
		}
		return strings.Join(parts, ",")
	default:
		return "[object Object]"
	}
}
