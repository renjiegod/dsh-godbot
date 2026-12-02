package office

import (
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type sheetRange struct {
	lo, hi coordinate
	active bool
}

type coordinate struct {
	column, row int
}

func parseAddress(ref string) (coordinate, bool) {
	var out coordinate
	i := 0
	for i < len(ref) && ref[i] >= 'A' && ref[i] <= 'Z' {
		if i == 3 {
			return coordinate{}, false
		}
		out.column = out.column*26 + int(ref[i]-'A'+1)
		i++
	}
	if i == 0 || out.column > 16_384 || i == len(ref) || ref[i] == '0' || len(ref)-i > 7 {
		return coordinate{}, false
	}
	for ; i < len(ref); i++ {
		if ref[i] < '0' || ref[i] > '9' {
			return coordinate{}, false
		}
		out.row = out.row*10 + int(ref[i]-'0')
	}
	return out, out.row > 0 && out.row <= 1_048_576
}

func parseRange(raw *string) (sheetRange, error) {
	if raw == nil || *raw == "" {
		return sheetRange{}, nil
	}
	start, end, hasEnd := strings.Cut(*raw, ":")
	if !hasEnd {
		end = start
	}
	lo, loOK := parseAddress(start)
	hi, hiOK := parseAddress(end)
	if !loOK || !hiOK {
		return sheetRange{}, bad("args", "invalid range %s", *raw)
	}
	return sheetRange{lo: lo, hi: hi, active: true}, nil
}

func (wanted sheetRange) contains(at coordinate) bool {
	return !wanted.active ||
		(at.column >= wanted.lo.column && at.column <= wanted.hi.column &&
			at.row >= wanted.lo.row && at.row <= wanted.hi.row)
}

type cellReading struct {
	Value   any    `json:"v,omitempty"`
	Formula string `json:"f,omitempty"`
}

type rowReading struct {
	Row   *float64               `json:"row"`
	Cells map[string]cellReading `json:"cells"`
}

type sheetReading struct {
	Sheet string       `json:"sheet"`
	Range *string      `json:"range,omitempty"`
	Rows  []rowReading `json:"rows"`
}

func (book *workbook) read(name string, rangeArg *string) (sheetReading, error) {
	var selected *workbookSheet
	for _, sheet := range book.sheets {
		if sheet.Name != nil && *sheet.Name == name {
			selected = &sheet
			break
		}
	}
	if selected == nil {
		return sheetReading{}, bad("args", "no sheet named %s", name)
	}
	if book.pkg.parts[selected.Part] == nil {
		part := selected.Part
		if part == "" {
			part = "undefined"
		}
		return sheetReading{}, bad("args", "sheet part %s missing", part)
	}
	wanted, err := parseRange(rangeArg)
	if err != nil {
		return sheetReading{}, err
	}
	shared, err := book.sharedStrings()
	if err != nil {
		return sheetReading{}, err
	}
	formats, err := book.numberFormats()
	if err != nil {
		return sheetReading{}, err
	}
	epoch := 25_569
	if options := book.xml.first("workbookPr"); options != nil {
		if mode := options.value("date1904"); mode == "1" || strings.EqualFold(mode, "true") {
			epoch = 24_107
		}
	}
	doc, err := book.pkg.xml(selected.Part)
	if err != nil {
		return sheetReading{}, err
	}
	result := sheetReading{Sheet: name, Range: rangeArg, Rows: []rowReading{}}
	doc.each("row", func(row *element) {
		cells := make(map[string]cellReading)
		for _, cell := range row.children("c") {
			ref := cell.value("r")
			if wanted.active {
				at, valid := parseAddress(ref)
				if !valid || !wanted.contains(at) {
					continue
				}
			} else if cell.attribute("", "r") == nil {
				ref = "null"
			}
			cells[ref] = readCell(cell, shared, formats, epoch)
		}
		if len(cells) != 0 {
			var rowNumber *float64
			if value := spreadsheetNumber(row.value("r")); !math.IsNaN(value) && !math.IsInf(value, 0) {
				rowNumber = &value
			}
			result.Rows = append(result.Rows, rowReading{Row: rowNumber, Cells: cells})
		}
	})
	return result, nil
}

func (book *workbook) sharedStrings() ([]string, error) {
	const key = "xl/sharedStrings.xml"
	if book.pkg.parts[key] == nil {
		return nil, nil
	}
	doc, err := book.pkg.xml(key)
	if err != nil {
		return nil, err
	}
	var values []string
	doc.each("si", func(el *element) {
		values = append(values, *el.text())
	})
	return values, nil
}

type numberFormat struct {
	builtinDate bool
	custom      string
}

func (book *workbook) numberFormats() ([]numberFormat, error) {
	const key = "xl/styles.xml"
	if book.pkg.parts[key] == nil {
		return nil, nil
	}
	doc, err := book.pkg.xml(key)
	if err != nil {
		return nil, err
	}
	custom := make(map[int]string)
	doc.each("numFmt", func(el *element) {
		if id, err := strconv.Atoi(el.value("numFmtId")); err == nil {
			custom[id] = el.value("formatCode")
		}
	})
	var formats []numberFormat
	for _, el := range doc.first("cellXfs").children("") {
		id, _ := strconv.Atoi(el.value("numFmtId"))
		format := numberFormat{custom: custom[id]}
		switch id {
		case 14, 15, 16, 17, 22, 45, 46, 47:
			format.builtinDate = true
		}
		formats = append(formats, format)
	}
	return formats, nil
}

func readCell(cell *element, shared []string, formats []numberFormat, epoch int) cellReading {
	out := cellReading{}
	if formula := cell.first("f").text(); formula != nil {
		out.Formula = *formula
	}
	cached := cell.first("v").text()
	switch cell.value("t") {
	case "inlineStr":
		text := cell.first("is")
		if text == nil {
			text = cell
		}
		out.Value = *text.text()
	case "b":
		out.Value = cached != nil && *cached == "1"
	case "s":
		if cached != nil {
			value := spreadsheetNumber(*cached)
			if value >= 0 && value < float64(len(shared)) && math.Trunc(value) == value {
				out.Value = shared[int(value)]
			} else {
				out.Value = "#SST" + *cached
			}
		}
	default:
		if cached != nil {
			out.Value = *cached
		}
		// String and error cells retain their cached text, regardless of style.
		if cached != nil && cell.value("t") != "str" && cell.value("t") != "e" {
			style, err := strconv.Atoi(cell.value("s"))
			if cell.value("s") == "" {
				err = nil
			}
			if err == nil && style >= 0 && style < len(formats) {
				number := spreadsheetNumber(*cached)
				format := formats[style]
				if format.builtinDate || formatLooksLikeDate(format.custom, number) {
					if date, ok := isoDate(number, epoch, strings.Contains(*cached, ".")); ok {
						out.Value = date
					}
				}
			}
		}
	}
	return out
}

func spreadsheetNumber(text string) float64 {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return 0
	}
	value, err := strconv.ParseFloat(trimmed, 64)
	if err != nil {
		return math.NaN()
	}
	return value
}

var (
	formatLiterals  = regexp.MustCompile(`"[^"]*"|\\.|_.|\*.`)
	formatCondition = regexp.MustCompile(`\[(<=|>=|<>|=|<|>)(-?\d+(?:\.\d+)?)\]`)
	formatBracket   = regexp.MustCompile(`\[[^\]]*\]`)
)

func formatLooksLikeDate(code string, value float64) bool {
	if code == "" {
		return false
	}
	parts := strings.SplitN(formatLiterals.ReplaceAllString(code, ""), ";", 4)
	parts = parts[:min(len(parts), 3)]
	var section string
	hasCondition := false
	for _, part := range parts {
		if formatCondition.MatchString(part) {
			hasCondition = true
			break
		}
	}
	if hasCondition {
		for _, part := range parts {
			match := formatCondition.FindStringSubmatch(part)
			if len(match) == 0 || conditionMatches(value, match[1], spreadsheetNumber(match[2])) {
				section = part
				break
			}
		}
	} else {
		section = parts[0]
		if value < 0 && len(parts) > 1 {
			section = parts[1]
		} else if value == 0 && len(parts) > 2 {
			section = parts[2]
		}
	}
	section = formatBracket.ReplaceAllStringFunc(strings.ToLower(section), func(bracket string) string {
		tokens := bracket[1 : len(bracket)-1]
		if tokens != "" && strings.Trim(tokens, "hms") == "" {
			return tokens
		}
		return ""
	})
	return strings.ContainsAny(section, "ymdhs")
}

func conditionMatches(value float64, op string, target float64) bool {
	switch op {
	case "<":
		return value < target
	case "<=":
		return value <= target
	case ">":
		return value > target
	case ">=":
		return value >= target
	case "=":
		return value == target
	default:
		return value != target
	}
}

func isoDate(number float64, epoch int, withTime bool) (string, bool) {
	millis := (number - float64(epoch)) * 86_400_000
	if math.IsNaN(millis) || math.Abs(millis) > 8_640_000_000_000_000 {
		return "", false
	}
	instant := time.UnixMilli(int64(millis)).UTC()
	pattern := "2006-01-02"
	if withTime {
		pattern += "T15:04:05"
	}
	return instant.Format(pattern), true
}
