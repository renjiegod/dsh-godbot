package office

import (
	"bytes"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

func pptxLayoutOutput(pkg *documentPackage, opts options, source string) (layoutReport, error) {
	report, err := pptxLayout(pkg, opts.slides)
	if err != nil || !opts.autofit || len(report.Findings) == 0 {
		return report, err
	}
	deck, err := pkg.xml(presentationMain)
	if err != nil {
		return layoutReport{}, err
	}
	refs, err := presentationParts(pkg, deck)
	if err != nil {
		return layoutReport{}, err
	}
	targets := map[int]map[string]bool{}
	for _, item := range report.Findings {
		switch issue := item.(type) {
		case offSlideFinding:
			requestAutofit(targets, issue.Slide, issue.Shape)
		case overlapFinding:
			for _, name := range issue.Shapes {
				requestAutofit(targets, issue.Slide, name)
			}
		}
	}
	edits := make(map[string][]byte)
	for index, ref := range refs {
		names := targets[index+1]
		if len(names) == 0 {
			continue
		}
		src := edits[ref.part]
		if src == nil {
			part := pkg.parts[ref.part]
			src, err = readCleanPart(part)
			if err != nil {
				return layoutReport{}, bad("package", "%s: %v", ref.part, err)
			}
		}
		changed, namesSet, err := addNormalAutofit(src, names)
		if err != nil {
			return layoutReport{}, bad("xml", "%s: %v", ref.part, err)
		}
		if len(namesSet) == 0 {
			continue
		}
		edits[ref.part] = changed
		for _, name := range namesSet {
			report.AutofitApplied = append(report.AutofitApplied, strconv.Itoa(index+1)+":"+name)
		}
	}
	if len(edits) == 0 {
		return report, nil
	}
	output := opts.output
	if opts.inPlace {
		output = source
	}
	if output == "" {
		return layoutReport{}, bad("usage", "an edit writes to -o <file> or --in-place")
	}
	if err := writeOfficeReplacement(output, pkg, edits); err != nil {
		return layoutReport{}, err
	}
	report.File = output
	return report, nil
}

func requestAutofit(targets map[int]map[string]bool, slide int, name *string) {
	if targets[slide] == nil {
		targets[slide] = map[string]bool{}
	}
	targets[slide][stringOr(name, "")] = true
}

func addNormalAutofit(source []byte, names map[string]bool) ([]byte, []string, error) {
	root, err := indexOfficeXML(source)
	if err != nil {
		return nil, nil, err
	}
	var edits []xmlWhitespaceEdit
	var applied []string
	root.each(func(shape *xmlOffsets) {
		if shape.tag() != "p:sp" {
			return
		}
		name := shape.first("p:nvSpPr").first("p:cNvPr").attribute("name")
		if !names[name] {
			return
		}
		properties := shape.first("p:txBody").first("a:bodyPr")
		if properties == nil || properties.first("a:normAutofit") != nil {
			return
		}
		rawTag := string(properties.sourceTag(source))
		prefix := strings.TrimSuffix(rawTag, "bodyPr")
		normal := "<" + prefix + "normAutofit/>"
		if properties.openEnd == properties.end {
			slash := properties.end - 2
			edits = append(edits, xmlWhitespaceEdit{start: slash, end: properties.end,
				insert: ">" + normal + "</" + rawTag + ">"})
		} else {
			insertAt := properties.closeAt
			for _, item := range properties.children {
				switch item.tag() {
				case "a:noAutofit", "a:spAutoFit":
					edits = append(edits, xmlWhitespaceEdit{start: item.start, end: item.end})
				case "a:scene3d", "a:sp3d", "a:flatTx", "a:extLst":
					insertAt = min(insertAt, item.start)
				}
			}
			edits = append(edits, xmlWhitespaceEdit{start: insertAt, end: insertAt, insert: normal})
		}
		applied = append(applied, name)
	})
	if len(applied) == 0 {
		return source, nil, nil
	}
	changed, err := applyOfficeXMLEdits(source, edits)
	return changed, applied, err
}

func writeOfficeReplacement(target string, pkg *documentPackage, edits map[string][]byte) error {
	mode := os.FileMode(0o600)
	if existing, err := os.Lstat(target); err == nil {
		if !existing.Mode().IsRegular() {
			return bad("package", "output must be a regular Office archive: %s", target)
		}
		mode = existing.Mode().Perm()
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	updated := &documentPackage{parts: maps.Clone(pkg.parts), partNames: pkg.partNames}
	for name, content := range edits {
		data := content
		updated.parts[name] = &documentPart{size: uint64(len(data)), open: func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(data)), nil
		}}
	}
	file, err := os.CreateTemp(filepath.Dir(target), ".godbot-office-edit-")
	if err != nil {
		return err
	}
	path := file.Name()
	defer os.Remove(path)
	if err := errors.Join(writeOfficeArchive(file, updated, false), file.Chmod(mode), file.Close()); err != nil {
		return err
	}
	_, check, err := openDocument(path)
	if err != nil {
		return err
	}
	if err := check.Close(); err != nil {
		return err
	}
	return os.Rename(path, target)
}
