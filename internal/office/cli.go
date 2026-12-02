// Package office handles offline Office package inspection commands.
package office

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

const usage = `godbot office — inspect .docx, .pptx and .xlsx packages

check <file|directory> [--against original] [--fix (-o <new-file>|--in-place)]
pack <directory> <file> [--against original]
unpack <file> <directory>
sheet <png…|dir> -o <contact.png> [--cols 4] [--width 320]
docx read <file> [--changes]
docx fields <file>
docx edit <file> --ops <json|@file> (-o <new-file>|--in-place)
pptx inventory <file> [--slides position-or-part]
pptx layout <file> [--slides position-or-part] [--autofit -o <new-file>|--in-place]
pptx slides <file> --order 3,1,1,5 (-o <new-file>|--in-place)
pptx clean <file> [--dry-run|-o <new-file>|--in-place]
xlsx inventory <file>
xlsx read <file> --sheet <name> [--range A1:H40]`

type options struct {
	json      bool
	fix       bool
	changes   bool
	dryRun    bool
	autofit   bool
	inPlace   bool
	against   string
	output    string
	columns   string
	width     string
	slides    []string
	order     string
	ops       string
	sheet     string
	cellRange *string
	args      []string
}

func parseOptions(args []string) (options, error) {
	out := options{columns: "4", width: "320"}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			out.args = append(out.args, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(arg, "-") {
			out.args = append(out.args, arg)
			continue
		}
		flag, value, supplied := strings.Cut(arg, "=")
		switch flag {
		case "--json", "--fix", "--changes", "--dry-run", "--autofit", "--in-place":
			if supplied {
				return options{}, bad("usage", "%s takes no value", flag)
			}
			switch flag {
			case "--json":
				out.json = true
			case "--fix":
				out.fix = true
			case "--changes":
				out.changes = true
			case "--dry-run":
				out.dryRun = true
			case "--autofit":
				out.autofit = true
			case "--in-place":
				out.inPlace = true
			}
		case "--sheet", "--range", "--slides", "--order", "--ops", "--against", "-o", "--o", "--cols", "--width":
			if !supplied {
				if i+1 == len(args) || strings.HasPrefix(args[i+1], "-") {
					return options{}, bad("usage", "%s requires a value", flag)
				}
				i++
				value = args[i]
			}
			switch flag {
			case "--sheet":
				out.sheet = value
			case "--range":
				out.cellRange = &value
			case "--slides":
				out.slides = append(out.slides, value)
			case "--order":
				out.order = value
			case "--ops":
				out.ops = value
			case "--against":
				out.against = value
			case "-o", "--o":
				out.output = value
			case "--cols":
				out.columns = value
			case "--width":
				out.width = value
			}
		default:
			return options{}, bad("usage", "unknown option %s", flag)
		}
	}
	return out, nil
}

// Main runs a local Office command and returns its exit code.
func Main(args []string, stdout, stderr io.Writer) int {
	if len(args) == 1 && (args[0] == "-h" || args[0] == "--help") {
		fmt.Fprintln(stdout, usage)
		return 0
	}
	opts, err := parseOptions(args)
	var data any
	if err == nil {
		data, err = inspect(opts)
	}
	if err != nil {
		typed := commandError{code: "error", message: err.Error()}
		errors.As(err, &typed)
		if opts.json {
			writeJSON(stdout, struct {
				OK    bool    `json:"ok"`
				Error failure `json:"error"`
			}{Error: failure{Code: typed.code, Message: typed.message}})
		} else if typed.code == "usage" {
			fmt.Fprintln(stderr, typed.message)
			if typed.message != usage {
				fmt.Fprintln(stderr, usage)
			}
		} else {
			fmt.Fprintln(stderr, "office:", typed.message)
		}
		return 2
	}
	status := 0
	if findings, ok := data.(inspectionFindings); ok && findings.hasFindings() {
		status = 1
		if !opts.json {
			findings.printFindings(stdout)
			return status
		}
	}
	if opts.json {
		data = struct {
			OK   bool `json:"ok"`
			Data any  `json:"data"`
		}{OK: true, Data: data}
	}
	if err := writeJSON(stdout, data); err != nil {
		fmt.Fprintln(stderr, "office:", err)
		return 2
	}
	return status
}

type inspectionFindings interface {
	hasFindings() bool
	printFindings(io.Writer)
}

type failure struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func writeJSON(w io.Writer, data any) error {
	encoder := json.NewEncoder(w)
	encoder.SetEscapeHTML(false)
	return encoder.Encode(data)
}

func inspect(opts options) (any, error) {
	if len(opts.args) == 3 && opts.args[0] == "unpack" {
		return unpackOffice(opts.args[1], opts.args[2])
	}
	if len(opts.args) == 3 && opts.args[0] == "pack" {
		return packOffice(opts.args[1], opts.args[2], opts.against)
	}
	if len(opts.args) > 0 && opts.args[0] == "sheet" {
		return contactSheet(opts.args[1:], opts.output, opts.columns, opts.width)
	}
	if len(opts.args) == 2 && opts.args[0] == "check" {
		if opts.fix {
			return fixOffice(opts.args[1], opts)
		}
		return checkOffice(opts.args[1], opts.against)
	}
	if len(opts.args) != 3 {
		return nil, bad("usage", "%s", usage)
	}
	format, command, name := opts.args[0], opts.args[1], opts.args[2]
	switch format {
	case "docx":
		if command != "read" && command != "fields" && command != "edit" {
			return nil, bad("usage", "docx read|fields|edit")
		}
	case "pptx":
		switch command {
		case "inventory", "layout", "slides", "clean":
		default:
			return nil, bad("usage", "pptx inventory|layout|slides|clean")
		}
	case "xlsx":
		if command != "read" && command != "inventory" {
			return nil, bad("usage", "xlsx inventory|read")
		}
	default:
		return nil, bad("usage", "%s", usage)
	}
	pkg, file, err := openDocument(name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	if format == "docx" {
		switch command {
		case "fields":
			return docxFields(pkg)
		case "edit":
			return editWordDocument(pkg, opts, name)
		default:
			return docxRead(pkg, opts.changes)
		}
	}
	if format == "pptx" {
		switch command {
		case "layout":
			return pptxLayoutOutput(pkg, opts, name)
		case "slides":
			return editPresentationSlides(pkg, opts, name)
		case "clean":
			return cleanOffice(pkg, opts, name)
		default:
			return pptxInventory(pkg, opts.slides)
		}
	}
	if command == "read" && opts.sheet == "" {
		return nil, bad("usage", "xlsx read needs --sheet <name>")
	}
	book, err := loadWorkbook(pkg)
	if err != nil {
		return nil, err
	}
	if command == "inventory" {
		return book.inventory()
	}
	return book.read(opts.sheet, opts.cellRange)
}
