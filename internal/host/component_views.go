package host

import (
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Component views are data interpreted by Deep View in the client. The host
// admits known declarative controls and validates the submitted action against
// the exact rendered blueprint it saved for that card.
var componentViewFields = map[string]string{
	"stack": "children let", "row": "children let",
	"text": "text tone", "metric": "label value tone caption", "table": "columns rows",
	"chart": "kind categories series unit caption", "progress": "label percent value max valueLabel tone",
	"callout": "text tone", "sources": "items",
	"slider": "id label min max step value unit", "number": "id label min max step value unit",
	"choice": "id label options value", "toggle": "id label value",
	"options": "id options multi", "confirm": "id confirmLabel cancelLabel",
	"form": "id fields submitLabel cancelLabel", "submit": "id label",
}

var componentViewID = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]{0,79}$`)
var componentFormula = regexp.MustCompile(`^[A-Za-z0-9_().,+*/%<>=!&|?:'" \t\r\n-]+$`)

type viewValidation struct {
	nodes       int
	ids         map[string]bool
	interactive bool
}

func componentNumber(value any) (float64, bool) {
	var n float64
	switch value := value.(type) {
	case float64:
		n = value
	case json.Number:
		var err error
		n, err = value.Float64()
		if err != nil {
			return 0, false
		}
	case int64:
		n = float64(value)
	case int:
		n = float64(value)
	default:
		return 0, false
	}
	return n, !math.IsNaN(n) && !math.IsInf(n, 0)
}

func componentFormulaValue(value any) bool {
	formula := obj(value)
	text := str(formula["="])
	return len(formula) == 1 && len(text) <= 500 && componentFormula.MatchString(text)
}

func normalizeComponentView(value any, form bool) any {
	switch item := value.(type) {
	case []any:
		out := make([]any, 0, len(item))
		for _, child := range item {
			out = append(out, normalizeComponentView(child, form))
		}
		return out
	case map[string]any:
		if len(item) == 1 && item["item"] != nil {
			if list, ok := normalizeComponentView(item["item"], form).([]any); ok {
				return list
			}
		}
		out := object{}
		for key, child := range item {
			out[key] = normalizeComponentView(child, form || key == "fields")
			if (!form || key != "value") && slices.Contains([]string{"value", "percent", "min", "max", "step"}, key) {
				out[key] = componentNumericString(out[key])
			}
			if key == "values" {
				if list, ok := out[key].([]any); ok {
					for i, item := range list {
						list[i] = componentNumericString(item)
					}
				}
			}
		}
		return out
	default:
		return value
	}
}

func componentNumericString(value any) any {
	if text, ok := value.(string); ok {
		if n, err := strconv.ParseFloat(strings.TrimSpace(text), 64); err == nil && !math.IsInf(n, 0) && !math.IsNaN(n) {
			return n
		}
	}
	return value
}

func checkComponentView(title, raw any) (object, error) {
	name, valid := title.(string)
	if !valid {
		return nil, invalid("title: expected a string")
	}
	if size := len(jsStringify(raw)) + len(name); size > 8192 {
		return nil, invalid(fmt.Sprintf("The view is %d bytes; the limit is 8192.", size))
	}
	view := obj(normalizeComponentView(raw, false))
	check := viewValidation{ids: map[string]bool{}}
	if err := check.node(view, "view", 1); err != nil {
		return nil, err
	}
	return object{"title": strings.TrimSpace(name), "view": view, "interactive": check.interactive}, nil
}

func (c *viewValidation) node(node object, path string, depth int) error {
	c.nodes++
	if node == nil || depth > 8 || c.nodes > 64 {
		return invalid(path + ": invalid component or size limit exceeded")
	}
	kind := str(node["type"])
	fields, known := componentViewFields[kind]
	if !known {
		return invalid(path + ".type: unknown declarative component " + kind)
	}
	if err := checkViewKeys(node, path, "type "+fields); err != nil {
		return err
	}
	text := func(field string, required bool) error {
		value := node[field]
		if value == nil && !required {
			return nil
		}
		if s, ok := value.(string); ok && utf16Length(s) <= 2000 {
			return nil
		}
		return invalid(path + "." + field + ": expected a string")
	}
	withID := func() error {
		id := str(node["id"])
		if id == "" || componentForbiddenKey(id) || c.ids[id] {
			return invalid(path + ".id: expected a unique component id")
		}
		c.ids[id] = true
		return nil
	}
	switch kind {
	case "stack", "row":
		if raw, exists := node["let"]; exists {
			let := obj(raw)
			if depth != 1 || let == nil {
				return invalid(path + ".let: expected formulas in the outermost component")
			}
			for key, source := range let {
				if !componentViewID.MatchString(key) || !componentFormulaValue(object{"=": source}) {
					return invalid(path + ".let: invalid formula")
				}
			}
		}
		children, ok := node["children"].([]any)
		if !ok || len(children) == 0 || len(children) > 16 {
			return invalid(path + ".children: expected 1 to 16 components")
		}
		for i, child := range children {
			if err := c.node(obj(child), fmt.Sprintf("%s.children[%d]", path, i), depth+1); err != nil {
				return err
			}
		}
	case "text", "callout":
		if !componentFormulaValue(node["text"]) {
			if err := text("text", true); err != nil {
				return err
			}
		}
		tones := []string{"muted"}
		if kind == "callout" {
			tones = []string{"info", "good", "warn", "bad"}
		}
		if tone := node["tone"]; tone != nil && !componentFormulaValue(tone) && !slices.Contains(tones, str(tone)) {
			return invalid(path + ".tone: unknown tone")
		}
	case "metric", "progress":
		if err := text("label", kind == "metric"); err != nil {
			return err
		}
		if tone := node["tone"]; tone != nil && !componentFormulaValue(tone) && !slices.Contains([]string{"good", "warn", "bad"}, str(tone)) {
			return invalid(path + ".tone: unknown tone")
		}
		value := node["value"]
		if kind == "metric" {
			if !componentScalar(value) && !componentFormulaValue(value) {
				return invalid(path + ".value: expected a scalar")
			}
			return text("caption", false)
		}
		percent, hasPercent := node["percent"]
		if hasPercent {
			n, numeric := componentNumber(percent)
			if value != nil || node["max"] != nil || (!componentFormulaValue(percent) && (!numeric || n < 0 || n > 100)) {
				return invalid(path + ".percent: expected a number from 0 to 100")
			}
		} else {
			_, numeric := componentNumber(value)
			maximum, maxOK := componentNumber(node["max"])
			if (!numeric && !componentFormulaValue(value)) || ((!maxOK || maximum <= 0) && !componentFormulaValue(node["max"])) {
				return invalid(path + ": expected value and positive max")
			}
		}
	case "table":
		columns, columnsOK := node["columns"].([]any)
		rows, rowsOK := node["rows"].([]any)
		if !columnsOK || !rowsOK || len(columns) > 8 || len(rows) > 50 {
			return invalid(path + ": invalid table size")
		}
		for _, column := range columns {
			entry := obj(column)
			if _, label := entry["label"].(string); str(entry["key"]) == "" || !label || checkViewKeys(entry, path, "key label") != nil {
				return invalid(path + ".columns: invalid column")
			}
		}
		for _, row := range rows {
			cells, ok := row.([]any)
			if !ok || len(cells) > 8 {
				return invalid(path + ".rows: expected cells")
			}
			for _, cell := range cells {
				if cell != nil && !componentScalar(cell) && !componentFormulaValue(cell) || utf16Length(str(cell)) > 200 {
					return invalid(path + ".rows: invalid cell")
				}
			}
		}
	case "chart":
		if chart := str(node["kind"]); node["kind"] != nil && !slices.Contains([]string{"bar", "hbar", "line", "area", "donut"}, chart) {
			return invalid(path + ".kind: unknown chart")
		}
		cats, _ := node["categories"].([]any)
		series, _ := node["series"].([]any)
		if len(cats) == 0 || len(series) == 0 || (node["kind"] == "donut" && len(series) != 1) {
			return invalid(path + ": expected categories and series")
		}
		for _, label := range cats {
			if _, ok := label.(string); !ok {
				if _, ok := componentNumber(label); !ok {
					return invalid(path + ".categories: expected labels")
				}
			}
		}
		for _, raw := range series {
			entry := obj(raw)
			values, _ := entry["values"].([]any)
			if len(values) != len(cats) || checkViewKeys(entry, path, "name values") != nil {
				return invalid(path + ".series: expected values for each category")
			}
			for _, value := range values {
				if _, ok := componentNumber(value); !ok && !componentFormulaValue(value) {
					return invalid(path + ".series: expected numeric values")
				}
			}
		}
	case "sources":
		items, ok := node["items"].([]any)
		if !ok || len(items) == 0 {
			return invalid(path + ".items: expected sources")
		}
		for _, raw := range items {
			entry := obj(raw)
			link, err := url.Parse(str(entry["url"]))
			if strings.TrimSpace(str(entry["label"])) == "" || err != nil || link.Host == "" ||
				(!strings.EqualFold(link.Scheme, "http") && !strings.EqualFold(link.Scheme, "https")) || checkViewKeys(entry, path, "url label") != nil {
				return invalid(path + ".items: expected an http or https source")
			}
		}
	case "confirm", "submit", "form", "options", "slider", "number", "toggle", "choice":
		if err := withID(); err != nil {
			return err
		}
		switch kind {
		case "confirm", "submit":
			c.interactive = true
			for _, key := range []string{"confirmLabel", "cancelLabel", "label"} {
				if err := text(key, false); err != nil {
					return err
				}
			}
		case "form":
			c.interactive = true
			fields, ok := node["fields"].([]any)
			if !ok || len(fields) > 6 {
				return invalid(path + ".fields: expected up to 6 fields")
			}
			for _, key := range []string{"submitLabel", "cancelLabel"} {
				if err := text(key, false); err != nil {
					return err
				}
			}
			ids := map[string]bool{}
			for _, raw := range fields {
				field := obj(raw)
				id := str(field["id"])
				if _, label := field["label"].(string); id == "" || componentForbiddenKey(id) || ids[id] || !label ||
					checkViewKeys(field, path, "id label placeholder value multiline readOnly") != nil {
					return invalid(path + ".fields: invalid field")
				}
				ids[id] = true
				for _, key := range []string{"multiline", "readOnly"} {
					if _, ok := field[key].(bool); field[key] != nil && !ok {
						return invalid(path + ".fields: expected a boolean")
					}
				}
				for _, key := range []string{"label", "placeholder", "value"} {
					if v, ok := field[key].(string); field[key] != nil && (!ok || utf16Length(v) > 2000) {
						return invalid(path + ".fields: expected text")
					}
				}
			}
		case "options", "choice":
			c.interactive = c.interactive || kind == "options"
			options, ok := node["options"].([]any)
			if !ok || len(options) == 0 || (kind == "options" && len(options) > 8) {
				return invalid(path + ".options: invalid number of options")
			}
			fields := "label description"
			if kind == "choice" {
				fields = "label value"
				if err := checkNamedViewInput(node, path); err != nil {
					return err
				}
			}
			var selected []any
			labels := map[string]bool{}
			for _, raw := range options {
				option := obj(raw)
				label := str(option["label"])
				if strings.TrimSpace(label) == "" || labels[label] || checkViewKeys(option, path, fields) != nil ||
					(option["value"] != nil && !componentScalar(option["value"])) {
					return invalid(path + ".options: invalid option")
				}
				labels[label] = true
				if kind == "choice" {
					value := componentChoice(option)
					if slices.ContainsFunc(selected, func(previous any) bool { return sameViewScalar(previous, value) }) {
						return invalid(path + ".options: duplicate value")
					}
					selected = append(selected, value)
				}
			}
			if kind == "choice" && !validViewInput(node, defaultViewInput(node)) {
				return invalid(path + ".value: invalid choice")
			}
		case "slider", "number", "toggle":
			if err := checkNamedViewInput(node, path); err != nil {
				return err
			}
			if kind != "toggle" {
				for _, key := range []string{"min", "max", "step"} {
					if _, ok := componentNumber(node[key]); node[key] != nil && !ok {
						return invalid(path + "." + key + ": expected a number")
					}
				}
				minimum, hasMin := componentNumber(node["min"])
				maximum, hasMax := componentNumber(node["max"])
				step, hasStep := componentNumber(node["step"])
				if (kind == "slider" && (!hasMin || !hasMax)) || (hasMin && hasMax && maximum <= minimum) || (hasStep && step <= 0) {
					return invalid(path + ": invalid range")
				}
			}
			if (kind != "toggle" || node["value"] != nil) && !validViewInput(node, node["value"]) {
				return invalid(path + ".value: invalid input default")
			}
		}
	}
	return nil
}

func checkNamedViewInput(node object, path string) error {
	id := str(node["id"])
	if !componentViewID.MatchString(id) || strings.Contains(id, "-") || id == "true" || id == "false" {
		return invalid(path + ".id: expected an input name")
	}
	if _, ok := node["label"].(string); !ok {
		return invalid(path + ".label: expected a string")
	}
	return nil
}

func checkViewKeys(node object, path, allowed string) error {
	for key := range node {
		if !slices.Contains(strings.Fields(allowed), key) {
			return invalid(path + "." + key + ": unknown property")
		}
	}
	return nil
}

func componentScalar(value any) bool {
	switch value.(type) {
	case string, bool:
		return true
	default:
		_, ok := componentNumber(value)
		return ok
	}
}

func componentChoice(option object) any {
	if option["value"] != nil {
		return option["value"]
	}
	return option["label"]
}

func sameViewScalar(a, b any) bool {
	if x, ok := componentNumber(a); ok {
		y, ok := componentNumber(b)
		return ok && x == y
	}
	return componentScalar(a) && componentScalar(b) && a == b
}

func validViewInput(node object, value any) bool {
	switch str(node["type"]) {
	case "toggle":
		_, ok := value.(bool)
		return ok
	case "choice":
		return slices.ContainsFunc(objects(node["options"]), func(option object) bool {
			return sameViewScalar(componentChoice(option), value)
		})
	default:
		n, ok := componentNumber(value)
		minimum, hasMin := componentNumber(node["min"])
		maximum, hasMax := componentNumber(node["max"])
		return ok && (!hasMin || n >= minimum) && (!hasMax || n <= maximum)
	}
}

func defaultViewInput(node object) any {
	if value := node["value"]; value != nil {
		return value
	}
	switch str(node["type"]) {
	case "toggle":
		return false
	case "choice":
		options := objects(node["options"])
		if len(options) != 0 {
			return componentChoice(options[0])
		}
	case "slider", "number":
		minimum, _ := componentNumber(node["min"])
		return minimum
	}
	return nil
}

func validateComponentAnswer(view object, action string, values object) (object, error) {
	if view == nil || values == nil {
		return nil, invalid("values: expected an object")
	}
	inputs := map[string]object{}
	var control object
	var visit func(object)
	visit = func(node object) {
		id := str(node["id"])
		switch str(node["type"]) {
		case "slider", "number", "toggle", "choice":
			inputs[id] = node
		case "confirm", "options", "form", "submit":
			if id != "" && id == action {
				control = node
			}
		}
		for _, child := range objects(node["children"]) {
			visit(child)
		}
	}
	visit(view)
	if control == nil {
		return nil, invalid("action: no interactive component with this id")
	}
	out := object{}
	if raw, provided := values["inputs"]; provided {
		if obj(raw) == nil || len(inputs) == 0 {
			return nil, invalid("values.inputs: unexpected input values")
		}
		for id := range obj(raw) {
			if inputs[id] == nil {
				return nil, invalid("values.inputs: unknown input " + id)
			}
		}
	}
	if len(inputs) > 0 {
		given, checked := obj(values["inputs"]), object{}
		for id, node := range inputs {
			value, exists := given[id]
			if !exists {
				value = defaultViewInput(node)
			}
			if !validViewInput(node, value) {
				return nil, invalid("values.inputs." + id + ": invalid value")
			}
			checked[id] = value
		}
		out["inputs"] = checked
	}
	switch str(control["type"]) {
	case "confirm":
		confirmed, ok := values["confirmed"].(bool)
		if !ok {
			return nil, invalid("values.confirmed: expected a boolean")
		}
		out["confirmed"] = confirmed
	case "options":
		var labels []string
		for _, option := range objects(control["options"]) {
			labels = append(labels, str(option["label"]))
		}
		var selected []string
		for _, label := range strs(values["selected"]) {
			if slices.Contains(labels, label) && !slices.Contains(selected, label) {
				selected = append(selected, label)
				if !yes(control["multi"]) {
					break
				}
			}
		}
		if len(selected) == 0 {
			return nil, invalid("values.selected: select at least one option")
		}
		out["selected"] = selected
	case "form":
		if yes(values["canceled"]) {
			out["canceled"] = true
			break
		}
		if obj(values["fields"]) == nil {
			return nil, invalid("values.fields: expected an object")
		}
		fields, checked := objects(control["fields"]), object{}
		for id, raw := range obj(values["fields"]) {
			i := slices.IndexFunc(fields, func(field object) bool { return field["id"] == id })
			text, ok := raw.(string)
			if i < 0 || !ok || utf16Length(text) > 2000 {
				return nil, invalid("values.fields." + id + ": invalid field")
			}
			if yes(fields[i]["readOnly"]) {
				text = str(fields[i]["value"])
			}
			checked[id] = text
		}
		out["fields"] = checked
	}
	return out, nil
}
