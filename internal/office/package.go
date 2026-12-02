package office

import (
	"archive/zip"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"
	"syscall"
)

const (
	maxArchiveBytes = 128 << 20
	maxPackageBytes = 256 << 20
	maxXMLBytes     = 32 << 20
	maxPackageParts = 8192
	maxCentralBytes = 8 << 20
	maxXMLDepth     = 64
	maxXMLElements  = 1_000_000
)

type commandError struct {
	code, message string
}

func (e commandError) Error() string { return e.message }

func bad(code, format string, args ...any) error {
	return commandError{code: code, message: fmt.Sprintf(format, args...)}
}

type documentPackage struct {
	parts     map[string]*documentPart
	partNames []string
}

type documentPart struct {
	size uint64
	open func() (io.ReadCloser, error)
}

func openDocument(name string) (*documentPackage, io.Closer, error) {
	// A named pipe or device must not be treated as a local document.
	file, err := os.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, bad("usage", "no such file: %s", name)
	}
	if err != nil {
		return nil, nil, err
	}
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, nil, err
	}
	if info.IsDir() {
		file.Close()
		return openDocumentDirectory(name, info)
	}
	pkg, err := readPackage(file, info)
	if err != nil {
		file.Close()
		return nil, nil, err
	}
	return pkg, file, nil
}

func readPackage(file *os.File, info fs.FileInfo) (*documentPackage, error) {
	if !info.Mode().IsRegular() || info.Size() > maxArchiveBytes {
		return nil, bad("zip", "workbook must be a regular ZIP file of at most %d bytes", maxArchiveBytes)
	}
	if err := checkZIPDirectory(file, info.Size()); err != nil {
		return nil, err
	}
	archive, err := zip.NewReader(file, info.Size())
	if errors.Is(err, zip.ErrFormat) {
		return nil, bad("zip", "not a ZIP file: no end of central directory")
	}
	if err != nil {
		return nil, bad("zip", "%v", err)
	}
	if len(archive.File) > maxPackageParts {
		return nil, bad("zip", "workbook has too many ZIP members")
	}
	parts := make(map[string]*documentPart, len(archive.File))
	partNames := make([]string, 0, len(archive.File))
	expanded := uint64(0)
	for _, member := range archive.File {
		name := strings.TrimSuffix(member.Name, "/")
		if !validPartName(name) {
			return nil, bad("zip", "zip: unsafe member name %s", member.Name)
		}
		if member.FileInfo().IsDir() {
			continue
		}
		if !member.Mode().IsRegular() || member.Flags&1 != 0 ||
			(member.Method != zip.Store && member.Method != zip.Deflate) {
			return nil, bad("zip", "unsupported ZIP member %s", member.Name)
		}
		if parts[name] != nil {
			return nil, bad("zip", "duplicate ZIP member %s", name)
		}
		if member.UncompressedSize64 > maxPackageBytes-expanded {
			return nil, bad("zip", "workbook content exceeds %d bytes", maxPackageBytes)
		}
		expanded += member.UncompressedSize64
		parts[name] = &documentPart{size: member.UncompressedSize64, open: member.Open}
		partNames = append(partNames, name)
	}
	return checkedDocument(parts, partNames)
}

func checkedDocument(parts map[string]*documentPart, partNames []string) (*documentPackage, error) {
	pkg := &documentPackage{parts: parts, partNames: partNames}
	if _, err := pkg.xml("[Content_Types].xml"); err != nil {
		return nil, err
	}
	return pkg, nil
}

// Cap the central directory before archive/zip allocates its member list.
func checkZIPDirectory(file io.ReaderAt, size int64) error {
	const recordSize = 22
	tail := make([]byte, min(size, recordSize+65_535))
	if _, err := file.ReadAt(tail, size-int64(len(tail))); err != nil {
		return bad("zip", "cannot read ZIP directory: %v", err)
	}
	for i := len(tail) - recordSize; i >= 0; i-- {
		record := tail[i:]
		if binary.LittleEndian.Uint32(record) != 0x06054b50 ||
			i+recordSize+int(binary.LittleEndian.Uint16(record[20:])) != len(tail) {
			continue
		}
		onDisk := binary.LittleEndian.Uint16(record[8:])
		count := binary.LittleEndian.Uint16(record[10:])
		length := binary.LittleEndian.Uint32(record[12:])
		offset := binary.LittleEndian.Uint32(record[16:])
		if count == 0xffff || length == 0xffffffff || offset == 0xffffffff {
			return bad("zip", "zip64 archives are not supported")
		}
		if binary.LittleEndian.Uint32(record[4:]) != 0 || onDisk != count {
			return bad("zip", "multi-disk ZIP archives are not supported")
		}
		if count > maxPackageParts || length > maxCentralBytes {
			return bad("zip", "workbook ZIP directory exceeds its limits")
		}
		if int64(offset)+int64(length) != size-int64(len(tail)-i) {
			return bad("zip", "corrupt central directory")
		}
		return nil
	}
	return bad("zip", "not a ZIP file: no end of central directory")
}

func validPartName(name string) bool {
	return name != "." && fs.ValidPath(name) && !strings.ContainsAny(name, "\\:\x00")
}

func (p *documentPackage) xml(name string) (*element, error) {
	member := p.parts[name]
	if member == nil {
		return nil, bad("package", "%s missing", name)
	}
	if member.size > maxXMLBytes {
		return nil, bad("zip", "%s exceeds %d bytes", name, maxXMLBytes)
	}
	reader, err := member.open()
	if err != nil {
		return nil, bad("zip", "%s: %v", name, err)
	}
	defer reader.Close()
	limited := &io.LimitedReader{R: reader, N: int64(member.size) + 1}
	document, err := readXML(limited)
	if limited.N == 0 || errors.Is(err, zip.ErrChecksum) || errors.Is(err, zip.ErrFormat) {
		return nil, bad("zip", "corrupt data or size mismatch for %s", name)
	}
	if err != nil {
		return nil, bad("xml", "XML not well-formed: %s: %v", name, err)
	}
	return document, nil
}

const (
	relationshipNamespace       = "http://schemas.openxmlformats.org/officeDocument/2006/relationships"
	strictRelationshipNamespace = "http://purl.oclc.org/ooxml/officeDocument/relationships"
)

type relationship struct {
	id, kind, target, mode string
}

func (p *documentPackage) relationships(owner string) (map[string]relationship, error) {
	items, err := p.relationshipList(owner)
	if err != nil {
		return nil, err
	}
	rels := make(map[string]relationship, len(items))
	for _, item := range items {
		rels[item.id] = item
	}
	return rels, nil
}

func (p *documentPackage) relationshipList(owner string) ([]relationship, error) {
	name := path.Join(path.Dir(owner), "_rels", path.Base(owner)+".rels")
	if p.parts[name] == nil {
		return nil, nil
	}
	doc, err := p.xml(name)
	if err != nil {
		return nil, err
	}
	var rels []relationship
	for _, item := range doc.children("Relationship") {
		rels = append(rels, relationship{
			id: item.value("Id"), kind: item.value("Type"), target: item.value("Target"), mode: item.value("TargetMode"),
		})
	}
	return rels, nil
}

func (el *element) relationshipAttr(name string) *string {
	if el == nil {
		return nil
	}
	if attr := el.attribute(relationshipNamespace, name); attr != nil {
		return attr
	}
	return el.attribute(strictRelationshipNamespace, name)
}

func followPart(owner string, rel relationship) (string, error) {
	if rel.target == "" || rel.mode == "External" {
		return "", nil
	}
	target := path.Join(path.Dir(owner), rel.target)
	if strings.HasPrefix(rel.target, "/") {
		target = strings.TrimPrefix(rel.target, "/")
	}
	if !validPartName(target) {
		return "", bad("package", "invalid relationship target for %s", owner)
	}
	return target, nil
}

type element struct {
	name    string
	space   string
	attrs   []xml.Attr
	content []xmlContent
}

type xmlContent struct {
	child *element
	text  string
}

func readXML(input io.Reader) (*element, error) {
	decoder := xml.NewDecoder(input)
	var root *element
	var stack []*element
	count := 0
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			if root == nil || len(stack) != 0 {
				return nil, errors.New("missing XML root or closing tag")
			}
			return root, nil
		}
		if err != nil {
			return nil, err
		}
		switch value := token.(type) {
		case xml.Directive:
			return nil, errors.New("XML directives are unsupported")
		case xml.StartElement:
			count++
			if count > maxXMLElements || len(stack) >= maxXMLDepth {
				return nil, errors.New("XML structure exceeds workbook limits")
			}
			child := &element{name: value.Name.Local, space: value.Name.Space, attrs: value.Attr}
			if len(stack) == 0 {
				if root != nil {
					return nil, errors.New("multiple XML roots")
				}
				root = child
			} else {
				parent := stack[len(stack)-1]
				parent.content = append(parent.content, xmlContent{child: child})
			}
			stack = append(stack, child)
		case xml.EndElement:
			stack = stack[:len(stack)-1]
		case xml.CharData:
			if len(stack) == 0 {
				if strings.TrimSpace(string(value)) != "" {
					return nil, errors.New("character data outside the XML root")
				}
			} else {
				parent := stack[len(stack)-1]
				parent.content = append(parent.content, xmlContent{text: string(value)})
			}
		}
	}
}

func (el *element) attribute(space, name string) *string {
	for _, attr := range el.attrs {
		if attr.Name.Space == space && attr.Name.Local == name {
			return &attr.Value
		}
	}
	return nil
}

func (el *element) value(name string) string {
	if v := el.attribute("", name); v != nil {
		return *v
	}
	return ""
}

func (el *element) children(name string) []*element {
	var out []*element
	if el != nil {
		for _, item := range el.content {
			if item.child != nil && (name == "" || item.child.name == name) {
				out = append(out, item.child)
			}
		}
	}
	return out
}

func (el *element) first(name string) *element {
	if el.name == name {
		return el
	}
	for _, item := range el.content {
		if item.child != nil {
			if found := item.child.first(name); found != nil {
				return found
			}
		}
	}
	return nil
}

func (el *element) each(name string, visit func(*element)) {
	if name == "" || el.name == name {
		visit(el)
	}
	for _, item := range el.content {
		if item.child != nil {
			item.child.each(name, visit)
		}
	}
}

func (el *element) text() *string {
	if el == nil {
		return nil
	}
	var text strings.Builder
	el.appendText(&text)
	str := text.String()
	return &str
}

func (el *element) appendText(text *strings.Builder) {
	for _, item := range el.content {
		if item.child != nil {
			item.child.appendText(text)
		} else {
			text.WriteString(item.text)
		}
	}
}
