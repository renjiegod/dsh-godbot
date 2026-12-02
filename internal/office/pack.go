package office

import (
	"archive/zip"
	"bytes"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
)

type packageWriteReport struct {
	File     string           `json:"file"`
	Findings []packageFinding `json:"findings,omitempty"`
}

func (report packageWriteReport) hasFindings() bool { return len(report.Findings) != 0 }

func (report packageWriteReport) printFindings(w io.Writer) {
	checkReport{Findings: report.Findings}.printFindings(w)
}

func packOffice(directory, target, baseline string) (packageWriteReport, error) {
	info, err := os.Stat(directory)
	if err != nil {
		return packageWriteReport{}, err
	}
	if !info.IsDir() {
		return packageWriteReport{}, bad("usage", "pack requires an unpacked directory")
	}
	pkg, root, err := openDocumentDirectory(directory, info)
	if err != nil {
		return packageWriteReport{}, err
	}
	defer root.Close()

	file, err := os.CreateTemp(filepath.Dir(target), ".godbot-office-pack-")
	if err != nil {
		return packageWriteReport{}, err
	}
	name := file.Name()
	defer os.Remove(name)
	writeErr := writeOfficeArchive(file, pkg, true)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return packageWriteReport{}, err
	}
	checked, err := checkOffice(name, baseline)
	if err != nil {
		return packageWriteReport{}, err
	}
	if err := os.Rename(name, target); err != nil {
		return packageWriteReport{}, err
	}
	return packageWriteReport{File: target, Findings: checked.Findings}, nil
}

func writeOfficeArchive(output io.Writer, pkg *documentPackage, normalizeWhitespace bool) error {
	archive := zip.NewWriter(output)
	// The content type manifest goes first, as in the frozen writer.
	names := []string{"[Content_Types].xml"}
	for _, name := range pkg.partNames {
		if name != names[0] {
			names = append(names, name)
		}
	}
	for _, name := range names {
		dest, err := archive.Create(name)
		if err == nil {
			if normalizeWhitespace {
				err = writeOfficePart(dest, name, pkg.parts[name], false)
			} else {
				err = copyOfficePart(dest, name, pkg.parts[name])
			}
		}
		if err != nil {
			archive.Close()
			return err
		}
	}
	return archive.Close()
}

func writeOfficePart(output io.Writer, name string, part *documentPart, pretty bool) error {
	if part.size > maxXMLBytes || (!strings.HasSuffix(name, ".xml") && !strings.HasSuffix(name, ".rels")) {
		return copyOfficePart(output, name, part)
	}
	file, err := part.open()
	if err != nil {
		return bad("package", "%s: %v", name, err)
	}
	defer file.Close()
	input := io.LimitReader(file, int64(part.size)+1)
	source, err := io.ReadAll(input)
	if err != nil || uint64(len(source)) != part.size {
		return bad("package", "%s could not be read at its declared size", name)
	}
	_, err = output.Write(formatPackageXML(source, pretty))
	return err
}

func copyOfficePart(output io.Writer, name string, part *documentPart) error {
	file, err := part.open()
	if err != nil {
		return bad("package", "%s: %v", name, err)
	}
	defer file.Close()
	input := io.LimitReader(file, int64(part.size)+1)
	written, err := io.Copy(output, input)
	if err != nil {
		return err
	}
	if uint64(written) != part.size {
		return bad("package", "%s could not be read at its declared size", name)
	}
	return nil
}

func withOfficeEdits(pkg *documentPackage, edits map[string][]byte) *documentPackage {
	updated := &documentPackage{parts: maps.Clone(pkg.parts), partNames: make([]string, 0, len(pkg.partNames))}
	for _, name := range pkg.partNames {
		data, changed := edits[name]
		if changed && data == nil {
			delete(updated.parts, name)
			continue
		}
		updated.partNames = append(updated.partNames, name)
		if changed {
			updated.parts[name] = memoryOfficePart(data)
		}
	}
	return updated
}

func memoryOfficePart(data []byte) *documentPart {
	return &documentPart{size: uint64(len(data)), open: func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(data)), nil
	}}
}

func writeOfficeReplacement(target string, updated *documentPackage) error {
	mode := os.FileMode(0o600)
	if existing, err := os.Lstat(target); err == nil {
		if !existing.Mode().IsRegular() {
			return bad("package", "output must be a regular Office archive: %s", target)
		}
		mode = existing.Mode().Perm()
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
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
